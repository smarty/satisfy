package storage

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"

	"github.com/smarty/assertions/should"
	"github.com/smarty/gcs"
	"github.com/smarty/gunit"
	"github.com/smarty/satisfy/v2/internal/model"
)

func TestGoogleCloudStorageClientFixture(t *testing.T) {
	gunit.Run(new(GoogleCloudStorageClientFixture), t)
}

type GoogleCloudStorageClientFixture struct {
	*gunit.Fixture
	transport *fakeTransport
	client    *GoogleCloudStorageClient
	address   url.URL
}

func (this *GoogleCloudStorageClientFixture) Setup() {
	this.transport = &fakeTransport{status: http.StatusOK, header: http.Header{}}
	credentials := StaticCredentials(gcs.Credentials{BearerToken: "Bearer token"})
	this.client = NewGoogleCloudStorageClient(&http.Client{Transport: this.transport}, credentials, []int{http.StatusOK})
	this.address = url.URL{Scheme: "gcs", Host: "bucket", Path: "/package/manifest.json"}
}

func (this *GoogleCloudStorageClientFixture) upload(ifGenerationMatch *int64) error {
	return this.client.Upload(context.Background(), model.UploadRequest{
		RemoteAddress:     this.address,
		Body:              strings.NewReader("{}"),
		Size:              2,
		ContentType:       "application/json",
		Checksum:          []byte("0123456789abcdef"),
		IfGenerationMatch: ifGenerationMatch,
	})
}

func (this *GoogleCloudStorageClientFixture) TestConditionalUploadSendsGenerationPrecondition() {
	generation := int64(42)
	this.So(this.upload(&generation), should.BeNil)
	this.So(this.transport.request.Header.Get("x-goog-if-generation-match"), should.Equal, "42")
}

// With private-key credentials the request is signed, and GCS rejects any
// x-goog-* header that is not part of the string-to-sign.
func (this *GoogleCloudStorageClientFixture) TestConditionalUploadSignsGenerationPrecondition() {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	this.So(err, should.BeNil)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	this.So(err, should.BeNil)
	credentials, err := gcs.NewCredentials("signer@example.iam.gserviceaccount.com", der)
	this.So(err, should.BeNil)
	this.client = NewGoogleCloudStorageClient(&http.Client{Transport: this.transport},
		StaticCredentials(credentials), []int{http.StatusOK})

	generation := int64(42)
	this.So(this.upload(&generation), should.BeNil)

	request := this.transport.request
	this.So(request.Header.Get("x-goog-if-generation-match"), should.Equal, "42")
	query := request.URL.Query()
	stringToSign := "PUT\n" +
		base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")) + "\n" +
		"application/json\n" +
		query.Get("Expires") + "\n" +
		"x-goog-if-generation-match:42\n" +
		"/bucket/package/manifest.json"
	signature, err := base64.StdEncoding.DecodeString(query.Get("Signature"))
	this.So(err, should.BeNil)
	sum := sha256.Sum256([]byte(stringToSign))
	this.So(rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], signature), should.BeNil)
}

func (this *GoogleCloudStorageClientFixture) TestUnconditionalUploadSendsNoPrecondition() {
	this.So(this.upload(nil), should.BeNil)
	this.So(this.transport.request.Header.Values("x-goog-if-generation-match"), should.BeEmpty)
}

func (this *GoogleCloudStorageClientFixture) TestFailedPreconditionIsReported() {
	this.transport.status = http.StatusPreconditionFailed
	generation := int64(0)
	err := this.upload(&generation)
	this.So(errors.Is(err, model.ErrPreconditionFailed), should.BeTrue)
	this.So(errors.Is(err, model.ErrRetryable), should.BeFalse)
}

// net/http may still be reading an attempt's body after Do returns. A late
// read of an abandoned attempt's body must not disturb the next attempt.
func (this *GoogleCloudStorageClientFixture) TestALateReadOfAnAbandonedAttemptDoesNotDisturbTheNextOne() {
	this.transport.readBody = 3 // the first attempt reads part of its body and is abandoned
	request := model.UploadRequest{RemoteAddress: this.address, Body: strings.NewReader("payload"), Size: 7}
	this.So(this.client.Upload(context.Background(), request), should.BeNil)
	abandoned := this.transport.request.Body

	this.transport.readBody = 0
	this.transport.beforeRead = func() { _, _ = abandoned.Read(make([]byte, 2)) }
	this.So(this.client.Upload(context.Background(), request), should.BeNil)

	this.So(this.transport.bodies, should.Resemble, []string{"pay", "payload"})
}

func (this *GoogleCloudStorageClientFixture) TestDownloadReportsObjectGeneration() {
	this.transport.header.Set("x-goog-generation", "1700000000000001")
	body, err := this.client.Download(context.Background(), this.address)
	this.So(err, should.BeNil)
	generational, ok := body.(model.Generational)
	this.So(ok, should.BeTrue)
	this.So(generational.Generation(), should.Equal, int64(1700000000000001))
}

func (this *GoogleCloudStorageClientFixture) TestSeekRequestsTheRangeAndAcceptsPartialContent() {
	this.client = NewGoogleCloudStorageClient(&http.Client{Transport: this.transport},
		StaticCredentials(gcs.Credentials{BearerToken: "Bearer token"}), []int{http.StatusOK, http.StatusPartialContent})
	this.transport.status = http.StatusPartialContent

	body, err := this.client.Seek(context.Background(), this.address, 10, 19)

	this.So(err, should.BeNil)
	this.So(body, should.NotBeNil)
	this.So(this.transport.request.Header.Get("Range"), should.Equal, "bytes=10-19")
}

func (this *GoogleCloudStorageClientFixture) TestSeekRefusesAResponseThatIgnoredTheRange() {
	this.client = NewGoogleCloudStorageClient(&http.Client{Transport: this.transport},
		StaticCredentials(gcs.Credentials{BearerToken: "Bearer token"}), []int{http.StatusOK, http.StatusPartialContent})
	this.transport.status = http.StatusOK // the whole object

	body, err := this.client.Seek(context.Background(), this.address, 10, 19)

	this.So(body, should.BeNil)
	this.So(err, should.NotBeNil)
	this.So(errors.Is(err, model.ErrRetryable), should.BeFalse)
}

func (this *GoogleCloudStorageClientFixture) TestServerErrorsAreRetryableForEveryOperation() {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		this.transport.status = status

		_, downloadErr := this.client.Download(context.Background(), this.address)
		_, seekErr := this.client.Seek(context.Background(), this.address, 0, 1)
		_, sizeErr := this.client.Size(context.Background(), this.address)
		uploadErr := this.upload(nil)

		for _, err := range []error{downloadErr, seekErr, sizeErr, uploadErr} {
			this.So(errors.Is(err, model.ErrRetryable), should.BeTrue)
			statusErr, ok := errors.AsType[*model.StatusCodeError](err)
			this.So(ok, should.BeTrue)
			this.So(statusErr.StatusCode(), should.Equal, status)
		}
	}
}

func (this *GoogleCloudStorageClientFixture) TestNotFoundIsNotRetryable() {
	this.transport.status = http.StatusNotFound
	_, err := this.client.Download(context.Background(), this.address)
	this.So(errors.Is(err, model.ErrNotFound), should.BeTrue)
	this.So(errors.Is(err, model.ErrRetryable), should.BeFalse)
}

func (this *GoogleCloudStorageClientFixture) TestUnauthorizedWithFixedCredentialsIsNotRetryable() {
	this.transport.status = http.StatusUnauthorized
	_, err := this.client.Download(context.Background(), this.address)
	this.So(errors.Is(err, model.ErrRetryable), should.BeFalse)
}

func (this *GoogleCloudStorageClientFixture) TestUnauthorizedRereadsRefreshableCredentials() {
	reader := &fakeCredentialsReader{}
	this.client = NewGoogleCloudStorageClient(&http.Client{Transport: this.transport},
		NewRefreshingCredentials(reader, "", DefaultCredentialsMaxAge), []int{http.StatusOK})
	this.transport.status = http.StatusUnauthorized

	_, err := this.client.Download(context.Background(), this.address)
	this.So(errors.Is(err, model.ErrRetryable), should.BeTrue)

	this.transport.status = http.StatusOK
	_, err = this.client.Download(context.Background(), this.address)
	this.So(err, should.BeNil)
	this.So(reader.values, should.HaveLength, 2) // read again after the 401
	this.So(this.transport.request.Header.Get("Authorization"), should.Equal, "Bearer 2")
}

func (this *GoogleCloudStorageClientFixture) TestTransportErrorsAreRetryableAndInspectable() {
	this.transport.err = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}

	_, err := this.client.Download(context.Background(), this.address)

	this.So(errors.Is(err, model.ErrRetryable), should.BeTrue)
	this.So(errors.Is(err, syscall.ECONNREFUSED), should.BeTrue)
	_, isNetError := errors.AsType[net.Error](err)
	this.So(isNetError, should.BeTrue)
}

// withoutCredentials makes the client find no credentials at all, as when
// none are configured in the environment.
func (this *GoogleCloudStorageClientFixture) withoutCredentials(expectedStatus ...int) *fakeCredentialsReader {
	reader := &fakeCredentialsReader{err: gcs.ErrCredentialsFailure}
	this.client = NewGoogleCloudStorageClient(&http.Client{Transport: this.transport},
		NewRefreshingCredentials(reader, "", DefaultCredentialsMaxAge), append([]int{http.StatusOK}, expectedStatus...))
	return reader
}

func (this *GoogleCloudStorageClientFixture) assertAnonymous(method string) {
	request := this.transport.request
	this.So(request.Method, should.Equal, method)
	this.So(request.URL.String(), should.Equal, "https://storage.googleapis.com/bucket/package/manifest.json")
	this.So(request.Header.Get("Authorization"), should.BeEmpty)
}

func (this *GoogleCloudStorageClientFixture) TestDownloadWithoutCredentialsIsSentAnonymously() {
	this.withoutCredentials()
	body, err := this.client.Download(context.Background(), this.address)
	this.So(err, should.BeNil)
	this.So(body, should.NotBeNil)
	this.assertAnonymous("GET")
}

func (this *GoogleCloudStorageClientFixture) TestSeekWithoutCredentialsIsSentAnonymously() {
	this.withoutCredentials(http.StatusPartialContent)
	this.transport.status = http.StatusPartialContent
	_, err := this.client.Seek(context.Background(), this.address, 10, 19)
	this.So(err, should.BeNil)
	this.assertAnonymous("GET")
	this.So(this.transport.request.Header.Get("Range"), should.Equal, "bytes=10-19")
}

func (this *GoogleCloudStorageClientFixture) TestSizeWithoutCredentialsIsSentAnonymously() {
	this.withoutCredentials()
	_, err := this.client.Size(context.Background(), this.address)
	this.So(err, should.BeNil)
	this.assertAnonymous("HEAD")
}

func (this *GoogleCloudStorageClientFixture) TestUploadWithoutCredentialsFailsWithoutSending() {
	this.withoutCredentials()
	err := this.upload(nil)
	this.So(errors.Is(err, gcs.ErrCredentialsFailure), should.BeTrue)
	this.So(this.transport.request, should.BeNil)
}

func (this *GoogleCloudStorageClientFixture) TestUnreadableCredentialsAreNotReplacedByAnonymousAccess() {
	reader := &fakeCredentialsReader{err: errors.New("unable to read file specified in [GOOGLE_APPLICATION_CREDENTIALS]")}
	this.client = NewGoogleCloudStorageClient(&http.Client{Transport: this.transport},
		NewRefreshingCredentials(reader, "", DefaultCredentialsMaxAge), []int{http.StatusOK})
	_, err := this.client.Download(context.Background(), this.address)
	this.So(err, should.NotBeNil)
	this.So(this.transport.request, should.BeNil)
}

func (this *GoogleCloudStorageClientFixture) TestAnonymousRefusalIsNotRetryableAndExplainsItself() {
	this.withoutCredentials()
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		this.transport.status = status

		_, downloadErr := this.client.Download(context.Background(), this.address)
		_, seekErr := this.client.Seek(context.Background(), this.address, 0, 1)
		_, sizeErr := this.client.Size(context.Background(), this.address)

		for _, err := range []error{downloadErr, seekErr, sizeErr} {
			this.So(errors.Is(err, model.ErrRetryable), should.BeFalse)
			this.So(err.Error(), should.ContainSubstring, "no Google credentials were found")
			statusErr, ok := errors.AsType[*model.StatusCodeError](err)
			this.So(ok, should.BeTrue)
			this.So(statusErr.StatusCode(), should.Equal, status)
		}
	}
}

func (this *GoogleCloudStorageClientFixture) TestAnonymousNotFoundIsStillNotFound() {
	this.withoutCredentials()
	this.transport.status = http.StatusNotFound
	_, err := this.client.Download(context.Background(), this.address)
	this.So(errors.Is(err, model.ErrNotFound), should.BeTrue)
	this.So(errors.Is(err, model.ErrRetryable), should.BeFalse)
}

func (this *GoogleCloudStorageClientFixture) TestForbiddenWithCredentialsDoesNotMentionAnonymousAccess() {
	this.transport.status = http.StatusForbidden
	_, err := this.client.Download(context.Background(), this.address)
	this.So(err.Error(), should.NotContainSubstring, "no Google credentials")
}

///////////////////////////////////////////////////////////////////////////////

type fakeTransport struct {
	err     error
	status  int
	header  http.Header
	request *http.Request

	readBody   int64  // when positive, read only this many bytes of the body
	beforeRead func() // runs before the body is read
	bodies     []string
}

func (this *fakeTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	this.request = request
	if this.err != nil {
		return nil, this.err
	}
	if this.beforeRead != nil {
		this.beforeRead()
	}
	if request.Body != nil {
		var body io.Reader = request.Body
		if this.readBody > 0 {
			body = io.LimitReader(body, this.readBody)
		}
		raw, _ := io.ReadAll(body)
		this.bodies = append(this.bodies, string(raw))
	}
	return &http.Response{
		StatusCode: this.status,
		Header:     this.header,
		Body:       io.NopCloser(bytes.NewReader(nil)),
		Request:    request,
	}, nil
}
