package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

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

// newReadRequest builds a GET or HEAD request. When no credentials can be
// discovered at all, the request is sent without them (anonymous is true),
// which succeeds for publicly readable objects. Credentials that are
// configured but cannot be read are still an error.
func (this *GoogleCloudStorageClient) newReadRequest(ctx context.Context, method string, address url.URL) (request *http.Request, anonymous bool, err error) {
	request, err = this.newRequest(ctx, method, address)
	if !errors.Is(err, gcs.ErrCredentialsFailure) {
		return request, false, err
	}
	target := url.URL{
		Scheme: anonymousScheme,
		Host:   anonymousHost,
		Path:   path.Join("/", address.Host, strings.TrimPrefix(address.Path, "/")),
	}
	request, err = http.NewRequestWithContext(ctx, method, target.String(), nil)
	return request, true, err
}

const (
	anonymousScheme = "https"
	anonymousHost   = "storage.googleapis.com"
)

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
		gcs.PutWithContent(io.NewSectionReader(request.Body, 0, request.Size)),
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
		return this.statusError(response.StatusCode, request.RemoteAddress, false)
	}
	return nil
}

func (this *GoogleCloudStorageClient) Download(ctx context.Context, address url.URL) (io.ReadCloser, error) {
	gcsRequest, anonymous, err := this.newReadRequest(ctx, "GET", address)
	if err != nil {
		return nil, err
	}
	return this.body(gcsRequest, address, anonymous, false)
}

// Seek downloads bytes start through end of the object at address. Storage
// that ignores the Range header answers 200 with the whole object, which
// would be appended at the wrong offset, so anything but 206 Partial Content
// fails, and is not retried: the same request would get the same answer.
func (this *GoogleCloudStorageClient) Seek(ctx context.Context, address url.URL, start, end int64) (io.ReadCloser, error) {
	gcsRequest, anonymous, err := this.newReadRequest(ctx, "GET", address)
	if err != nil {
		return nil, err
	}
	gcsRequest.Header.Add("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	return this.body(gcsRequest, address, anonymous, true)
}

// body sends request and returns the response body. When partial is set, the
// response must be 206 Partial Content (see Seek). anonymous reports that the
// request was sent without credentials (see newReadRequest).
func (this *GoogleCloudStorageClient) body(request *http.Request, address url.URL, anonymous, partial bool) (io.ReadCloser, error) {
	response, err := this.do(request)
	if err != nil {
		return nil, err
	}
	if !this.isExpectedStatus(response.StatusCode) {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return nil, this.statusError(response.StatusCode, address, anonymous)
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
	gcsRequest, anonymous, err := this.newReadRequest(ctx, "HEAD", address)
	if err != nil {
		return 0, err
	}
	response, err := this.do(gcsRequest)
	if err != nil {
		return 0, err
	}
	_ = response.Body.Close()
	if !this.isExpectedStatus(response.StatusCode) {
		return 0, this.statusError(response.StatusCode, address, anonymous)
	}
	return response.ContentLength, nil
}

// statusError reports an unexpected status, marking it retryable when sending
// the same request again may succeed. A 401 is retryable only when the
// credentials can be read again (they may have expired). A 401 or 403 to a
// request sent without credentials is not retryable, and says why it was
// sent without them.
func (this *GoogleCloudStorageClient) statusError(statusCode int, address url.URL, anonymous bool) error {
	err := model.NewStatusCodeError(statusCode, this.expectedStatus, address)
	if anonymous && (statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden) {
		return fmt.Errorf("%w (no Google credentials were found, so the request was sent without them, "+
			"which works only for publicly readable objects)", err)
	}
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
