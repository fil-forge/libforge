package retrieval_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/fil-forge/ucantone/execution"
	"github.com/fil-forge/ucantone/ipld/datamodel"
	"github.com/fil-forge/ucantone/testutil"
	"github.com/fil-forge/ucantone/transport"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/libforge/ucan/retrieval"
)

// startTestServer spins up a retrieval server that registers the given
// handler for `/content/retrieve` and returns its base URL plus the service
// issuer.
func startTestServer(t *testing.T, handler execution.HandlerFunc) (*url.URL, ucan.Issuer) {
	t.Helper()
	service := testutil.RandomIssuer(t)
	s := retrieval.NewServer(service)
	s.Handle(contentRetrieve.Command, handler)
	httpServer := httptest.NewServer(s)
	t.Cleanup(httpServer.Close)
	u, err := url.Parse(httpServer.URL)
	require.NoError(t, err)
	return u, service
}

func TestClient(t *testing.T) {
	t.Run("execute round trip", func(t *testing.T) {
		alice := testutil.RandomIssuer(t)
		blobBytes := []byte("retrieved blob bytes")

		serviceURL, service := startTestServer(t, func(req execution.Request, res execution.Response) error {
			require.NoError(t, res.SetMetadata(&retrieval.HTTPHeaderResponseContainer{
				Container:  container.New(),
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"application/octet-stream"},
				},
				Body: io.NopCloser(bytes.NewReader(blobBytes)),
			}))
			return res.SetSuccess(datamodel.Map{})
		})

		client, err := retrieval.NewClient(serviceURL)
		require.NoError(t, err)

		inv, err := contentRetrieve.Invoke(
			alice,
			alice.DID(),
			&datamodel.Map{},
			invocation.WithAudience(service.DID()),
		)
		require.NoError(t, err)

		res, err := client.Execute(execution.NewRequest(context.Background(), inv))
		require.NoError(t, err)

		// The receipt for the executed task should be a success.
		require.NotNil(t, res.Receipt())
		require.Equal(t, inv.Task().Link(), res.Receipt().Ran())
		_, x := res.Receipt().Out().Unpack()
		require.Nil(t, x)

		// The response metadata is a *HTTPHeaderResponseContainer carrying the
		// retrieved blob bytes — the caller is responsible for closing the body.
		hcRes, ok := res.Metadata().(*retrieval.HTTPHeaderResponseContainer)
		require.True(t, ok, "expected response metadata to be a *HTTPHeaderResponseContainer")
		require.Equal(t, http.StatusOK, hcRes.StatusCode)
		require.Equal(t, "application/octet-stream", hcRes.Header.Get("Content-Type"))

		body, err := io.ReadAll(hcRes.Body)
		require.NoError(t, err)
		require.NoError(t, hcRes.Body.Close())
		require.Equal(t, blobBytes, body)
	})

	t.Run("with HTTP headers adds headers to every request", func(t *testing.T) {
		alice := testutil.RandomIssuer(t)
		const headerName = "X-Test-Auth"
		const headerValue = "token-123"

		var seen []string
		serviceURL, service := startTestServer(t, func(req execution.Request, res execution.Response) error {
			hcReq, ok := req.Metadata().(*retrieval.HTTPHeaderRequestContainer)
			require.True(t, ok)
			seen = append(seen, hcReq.Header.Get(headerName))
			return res.SetSuccess(datamodel.Map{})
		})

		client, err := retrieval.NewClient(serviceURL, retrieval.WithHTTPHeaders(http.Header{
			headerName: []string{headerValue},
		}))
		require.NoError(t, err)

		for range 2 {
			inv, err := contentRetrieve.Invoke(
				alice,
				alice.DID(),
				&datamodel.Map{},
				invocation.WithAudience(service.DID()),
			)
			require.NoError(t, err)
			_, err = client.Execute(execution.NewRequest(context.Background(), inv))
			require.NoError(t, err)
		}

		require.Equal(t, []string{headerValue, headerValue}, seen)
	})

	t.Run("with event listener observes request and response", func(t *testing.T) {
		alice := testutil.RandomIssuer(t)

		serviceURL, service := startTestServer(t, func(req execution.Request, res execution.Response) error {
			return res.SetSuccess(datamodel.Map{})
		})

		listener := &recordingListener{}
		client, err := retrieval.NewClient(serviceURL, retrieval.WithEventListener(listener))
		require.NoError(t, err)

		inv, err := contentRetrieve.Invoke(
			alice,
			alice.DID(),
			&datamodel.Map{},
			invocation.WithAudience(service.DID()),
		)
		require.NoError(t, err)

		_, err = client.Execute(execution.NewRequest(context.Background(), inv))
		require.NoError(t, err)

		require.NotNil(t, listener.encoded, "OnRequestEncode should have been called")
		require.Len(t, listener.encoded.Invocations(), 1)
		require.Equal(t, inv.Task().Link(), listener.encoded.Invocations()[0].Task().Link())

		require.NotNil(t, listener.decoded, "OnResponseDecode should have been called")
		require.Len(t, listener.decoded.Receipts(), 1)
		require.Equal(t, inv.Task().Link(), listener.decoded.Receipts()[0].Ran())
	})

	t.Run("with HTTP client uses provided client", func(t *testing.T) {
		alice := testutil.RandomIssuer(t)

		serviceURL, service := startTestServer(t, func(req execution.Request, res execution.Response) error {
			return res.SetSuccess(datamodel.Map{})
		})

		httpClient := &http.Client{Transport: &countingTransport{inner: http.DefaultTransport}}
		client, err := retrieval.NewClient(serviceURL, retrieval.WithHTTPClient(httpClient))
		require.NoError(t, err)

		inv, err := contentRetrieve.Invoke(
			alice,
			alice.DID(),
			&datamodel.Map{},
			invocation.WithAudience(service.DID()),
		)
		require.NoError(t, err)

		_, err = client.Execute(execution.NewRequest(context.Background(), inv))
		require.NoError(t, err)

		require.Equal(t, 1, httpClient.Transport.(*countingTransport).count)
	})

	t.Run("the request carries the caller's context", func(t *testing.T) {
		alice := testutil.RandomIssuer(t)
		serviceURL, service := startTestServer(t, func(req execution.Request, res execution.Response) error {
			return res.SetSuccess(datamodel.Map{})
		})

		type key struct{}
		var got any
		httpClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			got = r.Context().Value(key{})
			return http.DefaultTransport.RoundTrip(r)
		})}
		client, err := retrieval.NewClient(serviceURL, retrieval.WithHTTPClient(httpClient))
		require.NoError(t, err)

		inv, err := contentRetrieve.Invoke(alice, alice.DID(), &datamodel.Map{}, invocation.WithAudience(service.DID()))
		require.NoError(t, err)

		ctx := context.WithValue(t.Context(), key{}, "caller")
		res, err := client.Execute(execution.NewRequest(ctx, inv))
		require.NoError(t, err)
		if hc, ok := res.Metadata().(*retrieval.HTTPHeaderResponseContainer); ok && hc.Body != nil {
			require.NoError(t, hc.Body.Close())
		}
		require.Equal(t, "caller", got)
	})

	t.Run("a canceled context aborts the request", func(t *testing.T) {
		alice := testutil.RandomIssuer(t)
		serviceURL, service := startTestServer(t, func(req execution.Request, res execution.Response) error {
			t.Error("the request reached the server")
			return res.SetSuccess(datamodel.Map{})
		})
		client, err := retrieval.NewClient(serviceURL)
		require.NoError(t, err)

		inv, err := contentRetrieve.Invoke(alice, alice.DID(), &datamodel.Map{}, invocation.WithAudience(service.DID()))
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = client.Execute(execution.NewRequest(ctx, inv))
		require.ErrorIs(t, err, context.Canceled)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type recordingListener struct {
	encoded ucan.Container
	decoded ucan.Container
}

func (l *recordingListener) OnRequestEncode(_ context.Context, ct ucan.Container) error {
	l.encoded = ct
	return nil
}

func (l *recordingListener) OnResponseDecode(_ context.Context, ct ucan.Container) error {
	l.decoded = ct
	return nil
}

type countingTransport struct {
	inner http.RoundTripper
	count int
}

func (t *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.count++
	return t.inner.RoundTrip(r)
}

func TestClientNamesTheStatusOfAResponseWithNoContainer(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "<html>502 Bad Gateway</html>")
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	client, err := retrieval.NewClient(proxyURL)
	require.NoError(t, err)
	alice := testutil.RandomIssuer(t)
	inv, err := contentRetrieve.Invoke(alice, alice.DID(), &datamodel.Map{})
	require.NoError(t, err)

	_, err = client.Execute(execution.NewRequest(context.Background(), inv))

	var statusErr *transport.HTTPStatusError
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, &transport.HTTPStatusError{StatusCode: http.StatusBadGateway, ContentType: "text/html"}, statusErr)
}

func TestOutboundDecodeNamesTheStatusOfANon2xxResponseWithNoContainer(t *testing.T) {
	cases := []struct {
		name   string
		status int
		header string
	}{
		{"no container header", http.StatusBadGateway, ""},
		{"a container header that does not decode", http.StatusNotFound, "not a container"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil))}
			res.Header.Set("Content-Type", "text/html")
			if tc.header != "" {
				res.Header.Set(retrieval.HTTPHeaderName, tc.header)
			}

			_, err := retrieval.DefaultHTTPHeaderOutboundCodec.Decode(res)

			var statusErr *transport.HTTPStatusError
			require.ErrorAs(t, err, &statusErr)
			require.Equal(t, &transport.HTTPStatusError{StatusCode: tc.status, ContentType: "text/html"}, statusErr)
		})
	}
}

func TestOutboundDecodeNamesTheMissingHeaderOfANon2xxResponse(t *testing.T) {
	res := &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil))}
	res.Header.Set("Content-Type", "text/html")

	_, err := retrieval.DefaultHTTPHeaderOutboundCodec.Decode(res)

	require.EqualError(t, err, `missing required "X-UCAN-Container" header: unexpected HTTP status 502 Bad Gateway (content type "text/html")`)
}

func TestOutboundDecodeRejectsA2xxResponseWithNoContainer(t *testing.T) {
	res := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil))}
	res.Header.Set("Content-Type", "text/html")

	_, err := retrieval.DefaultHTTPHeaderOutboundCodec.Decode(res)

	require.EqualError(t, err, `missing required "X-UCAN-Container" header in HTTP 200 response (content type "text/html")`)
}

func TestOutboundDecodeReturnsTheContainerOfANon2xxResponse(t *testing.T) {
	ctBytes, err := container.Encode(container.Base64Gzip, container.New())
	require.NoError(t, err)
	res := &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil))}
	res.Header.Set(retrieval.HTTPHeaderName, string(ctBytes))

	ct, err := retrieval.DefaultHTTPHeaderOutboundCodec.Decode(res)
	require.NoError(t, err)

	require.Equal(t, http.StatusNotFound, ct.(*retrieval.HTTPHeaderResponseContainer).StatusCode)
}

// closeRecorder is a response body that records whether it was closed.
type closeRecorder struct {
	io.Reader
	closed bool
}

func (c *closeRecorder) Close() error {
	c.closed = true
	return nil
}

func TestOutboundDecodeClosesTheBodyOfAResponseWithNoContainer(t *testing.T) {
	body := &closeRecorder{Reader: bytes.NewReader([]byte("<html>502 Bad Gateway</html>"))}
	res := &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: body}

	_, _ = retrieval.DefaultHTTPHeaderOutboundCodec.Decode(res)

	require.True(t, body.closed)
}
