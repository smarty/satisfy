package storage

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/smarty/gcs"
	"github.com/smarty/satisfy/v2/internal/model"
)

type GoogleCloudStorageClient struct {
	client         *http.Client
	credentials    CredentialsSource
	expectedStatus []int
}

func NewGoogleCloudStorageClient(client *http.Client, credentials CredentialsSource, expectedStatus []int) *GoogleCloudStorageClient {
	return &GoogleCloudStorageClient{client: client, credentials: credentials, expectedStatus: expectedStatus}
}

func (this *GoogleCloudStorageClient) newRequest(ctx context.Context, method string, address url.URL, options ...gcs.Option) (*http.Request, error) {
	credentials, err := this.credentials.Credentials(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not obtain Google credentials: %w", err)
	}
	options = append([]gcs.Option{
		gcs.WithContext(ctx),
		gcs.WithCredentials(credentials),
		gcs.WithBucket(address.Host),
		gcs.WithResource(address.Path),
	}, options...)
	return gcs.NewRequest(method, options...)
}

func (this *GoogleCloudStorageClient) do(request *http.Request) (*http.Response, error) {
	response, err := this.client.Do(request)
	if err != nil {
		if ctxErr := request.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("http error: %w (%w)", err, model.ErrRetryable)
	}
	return response, nil
}

func (this *GoogleCloudStorageClient) Upload(ctx context.Context, request model.UploadRequest) error {
	options := []gcs.Option{
		gcs.PutWithContent(withoutClose{Reader: request.Body}),
		gcs.PutWithContentLength(request.Size),
		gcs.PutWithContentMD5(request.Checksum),
		gcs.PutWithContentType(request.ContentType),
	}
	if request.IfGenerationMatch != nil {
		// Passed as an option (not set on the built request) so the gcs library
		// includes the header in the string-to-sign for private-key credentials.
		options = append(options, gcs.PutWithGeneration(strconv.FormatInt(*request.IfGenerationMatch, 10)))
	}
	gcsRequest, err := this.newRequest(ctx, "PUT", request.RemoteAddress, options...)
	if err != nil {
		return err
	}
	response, err := this.do(gcsRequest)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()

	_, _ = io.Copy(io.Discard, response.Body)

	if !this.isExpectedStatus(response.StatusCode) {
		return this.statusError(response.StatusCode, request.RemoteAddress)
	}
	return nil
}

func (this *GoogleCloudStorageClient) Download(ctx context.Context, address url.URL) (io.ReadCloser, error) {
	gcsRequest, err := this.newRequest(ctx, "GET", address)
	if err != nil {
		return nil, err
	}
	return this.body(gcsRequest, address, false)
}

// Seek downloads bytes start through end of the object at address. Storage
// that ignores the Range header answers 200 with the whole object, which
// would be appended at the wrong offset, so anything but 206 Partial Content
// fails, and is not retried: the same request would get the same answer.
func (this *GoogleCloudStorageClient) Seek(ctx context.Context, address url.URL, start, end int64) (io.ReadCloser, error) {
	gcsRequest, err := this.newRequest(ctx, "GET", address)
	if err != nil {
		return nil, err
	}
	gcsRequest.Header.Add("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	return this.body(gcsRequest, address, true)
}

// body sends request and returns the response body. When partial is set, the
// response must be 206 Partial Content (see Seek).
func (this *GoogleCloudStorageClient) body(request *http.Request, address url.URL, partial bool) (io.ReadCloser, error) {
	response, err := this.do(request)
	if err != nil {
		return nil, err
	}
	if !this.isExpectedStatus(response.StatusCode) {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return nil, this.statusError(response.StatusCode, address)
	}
	if partial && response.StatusCode != http.StatusPartialContent {
		_ = response.Body.Close() // don't read the whole object just to discard it
		return nil, fmt.Errorf("storage ignored the requested range of [%s] and answered %d instead of %d",
			address.String(), response.StatusCode, http.StatusPartialContent)
	}
	if generation, err := strconv.ParseInt(response.Header.Get("x-goog-generation"), 10, 64); err == nil {
		return generationBody{ReadCloser: response.Body, generation: generation}, nil
	}
	return response.Body, nil
}

// generationBody is a downloaded body that knows its object's generation.
type generationBody struct {
	io.ReadCloser
	generation int64
}

func (this generationBody) Generation() int64 { return this.generation }

// Size uses an HTTP HEAD to find out how many bytes are available in total.
func (this *GoogleCloudStorageClient) Size(ctx context.Context, address url.URL) (int64, error) {
	gcsRequest, err := this.newRequest(ctx, "HEAD", address)
	if err != nil {
		return 0, err
	}
	response, err := this.do(gcsRequest)
	if err != nil {
		return 0, err
	}
	_ = response.Body.Close()
	if !this.isExpectedStatus(response.StatusCode) {
		return 0, this.statusError(response.StatusCode, address)
	}
	return response.ContentLength, nil
}

// statusError reports an unexpected status, marking it retryable when sending
// the same request again may succeed. A 401 is retryable only when the
// credentials can be read again (they may have expired).
func (this *GoogleCloudStorageClient) statusError(statusCode int, address url.URL) error {
	err := model.NewStatusCodeError(statusCode, this.expectedStatus, address)
	if statusCode == http.StatusUnauthorized {
		invalidator, ok := this.credentials.(interface{ Invalidate() })
		if !ok {
			return err
		}
		invalidator.Invalidate()
		return fmt.Errorf("%w (%w)", err, model.ErrRetryable)
	}
	if this.isSafeRetryStatus(statusCode) {
		return fmt.Errorf("%w (%w)", err, model.ErrRetryable)
	}
	return err
}

func (this *GoogleCloudStorageClient) isSafeRetryStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func (this *GoogleCloudStorageClient) isExpectedStatus(statusCode int) bool {
	return slices.Contains(this.expectedStatus, statusCode)
}

// withoutClose hides any Close method on an upload body: net/http closes
// request bodies after sending, which would prevent the body from being
// rewound and sent again on retry.
type withoutClose struct{ io.Reader }
