package handler

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fasthttpd/fasthttpd/pkg/config"
	"github.com/fasthttpd/fasthttpd/pkg/logger"
	"github.com/mojatter/tree"
	"github.com/valyala/fasthttp"
)

func TestErrorPages(t *testing.T) {
	logBuf := new(bytes.Buffer)
	logger, err := logger.NewLoggerWriter(config.Log{}, logBuf)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &fasthttp.RequestCtx{}

	errorPages := NewErrorPages("", map[string]string{
		"root": "testdata/public",
		"400":  "/err/400.html",
		"404":  "/err/404.html",
		"5xx":  "/err/5xx.html",
	})

	tests := []struct {
		handle          func()
		wantStatusCode  int
		wantContentType string
		wantBody        string
		wantLogOutput   string
	}{
		{
			handle: func() {
				ctx.Request.Header.SetMethod(http.MethodGet)
				ctx.Request.SetRequestURI("/forbidden.html")
				ctx.Response.SetStatusCode(403)
				ctx.Response.Header.SetContentType("text/html; charset=utf-8")
				ctx.Response.SetBody([]byte("forbidden"))
			},
			wantStatusCode:  403,
			wantContentType: "text/html; charset=utf-8",
			wantBody:        "forbidden",
		}, {
			handle: func() {
				ctx.Request.Header.SetMethod(http.MethodGet)
				ctx.Request.SetRequestURI("/not-found.html")
				ctx.Response.SetStatusCode(404)
				ctx.Response.Header.SetContentType("text/html; charset=utf-8")
				ctx.Response.SetBody([]byte("not found"))
			},
			wantStatusCode:  404,
			wantContentType: "text/html; charset=utf-8",
			wantBody:        "Custom 404 Not Found",
		}, {
			handle: func() {
				ctx.Request.Header.SetMethod(http.MethodGet)
				ctx.Request.SetRequestURI("/internal-server-error.html")
				ctx.Response.SetStatusCode(500)
				ctx.Response.Header.SetContentType("text/html; charset=utf-8")
				ctx.Response.SetBody([]byte("internal server error"))
			},
			wantStatusCode:  500,
			wantContentType: "text/html; charset=utf-8",
			wantBody:        "Custom 5xx Error",
		}, {
			handle: func() {
				ctx.Request.Header.SetMethod(http.MethodGet)
				ctx.Request.SetRequestURI("/bad-gateway.html")
				ctx.Response.SetStatusCode(502)
				ctx.Response.Header.SetContentType("text/html; charset=utf-8")
				ctx.Response.SetBody([]byte("bad gateway"))
			},
			wantStatusCode:  502,
			wantContentType: "text/html; charset=utf-8",
			wantBody:        "Custom 5xx Error",
		}, {
			handle: func() {
				ctx.Request.Header.SetMethod(http.MethodGet)
				ctx.Request.SetRequestURI("/bad-request.html")
				ctx.Response.SetStatusCode(400)
			},
			wantStatusCode:  400,
			wantContentType: "text/html; charset=utf-8",
			wantBody:        `<!DOCTYPE html><html><head><title>400 Bad Request</title><style>h1,p { text-align: center; }</style></head><body><h1>400 Bad Request</h1></body></html>`,
			wantLogOutput:   `invalid ErrorPages.fs status 404 on "/err/400.html"`,
		},
	}

	for i, test := range tests {
		logBuf.Reset()
		ctx.Request.Reset()
		ctx.Response.Reset()
		ctx.Init(&ctx.Request, nil, logger)

		test.handle()
		errorPages.Handle(ctx)

		if got := ctx.Response.StatusCode(); got != test.wantStatusCode {
			t.Errorf("tests[%d] statusCode got %d; want %d", i, got, test.wantStatusCode)
		}
		if got := string(ctx.Response.Header.ContentType()); got != test.wantContentType {
			t.Errorf("tests[%d] contentType got %s; want %s", i, got, test.wantContentType)
		}
		if got := string(ctx.Response.Body()); got != test.wantBody {
			t.Errorf("tests[%d] body got %s; want %s", i, got, test.wantBody)
		}
		if got := strings.TrimSpace(logBuf.String()); !strings.HasSuffix(got, test.wantLogOutput) {
			t.Errorf("tests[%d] logOutput got %s; want %s", i, got, test.wantLogOutput)
		}
	}

	for status := errorPagesStatusOffset; status < errorPagesStatusUntil; status++ {
		i := status - errorPagesStatusOffset
		var wantPath string
		switch {
		case status == 400:
			wantPath = "/err/400.html"
		case status == 404:
			wantPath = "/err/404.html"
		case status >= 500:
			wantPath = "/err/5xx.html"
		}
		if got := string(errorPages.errorPaths[i]); got != wantPath {
			t.Errorf("errorPaths[%d] got %q; want %q", status, got, wantPath)
		}
		if got, want := errorPages.missing[i].Load(), status == 400; got != want {
			t.Errorf("missing[%d] got %v; want %v", status, got, want)
		}
	}
}

// unreadReader fails the test when read.
type unreadReader struct{ t *testing.T }

func (r unreadReader) Read([]byte) (int, error) {
	r.t.Error("body stream read")
	return 0, io.EOF
}

func TestSendDefaultError(t *testing.T) {
	testCases := []struct {
		caseName   string
		setBody    func(t *testing.T, ctx *fasthttp.RequestCtx)
		wantStream bool
		wantBody   string
	}{
		{
			caseName: "no body",
			setBody:  func(*testing.T, *fasthttp.RequestCtx) {},
			wantBody: `<!DOCTYPE html><html><head><title>404 Not Found</title><style>h1,p { text-align: center; }</style></head><body><h1>404 Not Found</h1></body></html>`,
		}, {
			caseName: "body",
			setBody:  func(_ *testing.T, ctx *fasthttp.RequestCtx) { ctx.Response.SetBodyString("gone") },
			wantBody: "gone",
		}, {
			caseName:   "body stream",
			setBody:    func(t *testing.T, ctx *fasthttp.RequestCtx) { ctx.Response.SetBodyStream(unreadReader{t}, -1) },
			wantStream: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Response.SetStatusCode(http.StatusNotFound)
			tc.setBody(t, ctx)
			SendDefaultError(ctx)

			if got := ctx.Response.IsBodyStream(); got != tc.wantStream {
				t.Fatalf("IsBodyStream got %v; want %v", got, tc.wantStream)
			}
			if tc.wantStream {
				return
			}
			if got := string(ctx.Response.Body()); got != tc.wantBody {
				t.Errorf("body got %s; want %s", got, tc.wantBody)
			}
		})
	}
}

func TestErrorPages_StreamedProxyError(t *testing.T) {
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("first\n")) //nolint:errcheck // proxy reads it
		w.(http.Flusher).Flush()
		// Idle until the test ends; the client must not wait for this.
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer backend.Close()

	defer close(release)

	proxy, err := NewProxyHandler(tree.Map{"url": tree.ToValue(backend.URL)}, logger.NilLogger)
	if err != nil {
		t.Fatal(err)
	}
	errorPages := &ErrorPages{}
	streamAndDisconnect(t, func(ctx *fasthttp.RequestCtx) {
		proxy(ctx)
		errorPages.Handle(ctx)
	}, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
}

func TestErrorPages_Concurrent(t *testing.T) {
	log, err := logger.NewLoggerWriter(config.Log{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	errorPages := NewErrorPages("", map[string]string{
		"root": "testdata/public",
		"400":  "/err/400.html",
		"404":  "/err/404.html",
	})

	testCases := []struct {
		caseName    string
		status      int
		wantBody    string
		wantMissing bool
	}{
		{caseName: "page", status: http.StatusNotFound, wantBody: "Custom 404 Not Found"},
		{caseName: "missing page", status: http.StatusBadRequest, wantBody: "<!DOCTYPE html><html><head><title>400 Bad Request", wantMissing: true},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()

					ctx := &fasthttp.RequestCtx{}
					ctx.Init(&fasthttp.Request{}, nil, log)
					ctx.Request.SetRequestURI("/missing")
					ctx.Response.SetStatusCode(tc.status)
					errorPages.Handle(ctx)
					if got := ctx.Response.StatusCode(); got != tc.status {
						t.Errorf("statusCode got %d; want %d", got, tc.status)
					}
					if got := string(ctx.Response.Body()); !strings.HasPrefix(got, tc.wantBody) {
						t.Errorf("body got %s; want prefix %s", got, tc.wantBody)
					}
				}()
			}
			wg.Wait()
			if got := errorPages.missing[tc.status-errorPagesStatusOffset].Load(); got != tc.wantMissing {
				t.Errorf("missing got %v; want %v", got, tc.wantMissing)
			}
		})
	}
}

func TestLookupErrorPath(t *testing.T) {
	all := map[string]string{"404": "/404", "40x": "/40x", "4xx": "/4xx", "xxx": "/xxx"}
	testCases := []struct {
		caseName     string
		statusToPath map[string]string
		status       int
		want         string
		wantNil      bool
	}{
		{caseName: "exact", statusToPath: all, status: 404, want: "/404"},
		{caseName: "40x", statusToPath: all, status: 401, want: "/40x"},
		{caseName: "4xx", statusToPath: all, status: 410, want: "/4xx"},
		{caseName: "xxx", statusToPath: all, status: 500, want: "/xxx"},
		{caseName: "empty value falls through", statusToPath: map[string]string{"404": "", "40x": "/40x"}, status: 404, want: "/40x"},
		{caseName: "no match", statusToPath: map[string]string{"root": "/public", "5xx": "/5xx"}, status: 404, wantNil: true},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			got := lookupErrorPath(tc.statusToPath, tc.status)
			if (got == nil) != tc.wantNil {
				t.Fatalf("got %q; want nil %v", got, tc.wantNil)
			}
			if string(got) != tc.want {
				t.Errorf("got %q; want %q", got, tc.want)
			}
		})
	}
}

func TestErrorPages_Headers(t *testing.T) {
	log, err := logger.NewLoggerWriter(config.Log{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	const customBody = "Custom 404 Not Found"
	defaultBody := "<!DOCTYPE html><html><head><title>503 Service Unavailable"
	upstreamEntityHeaders := map[string]string{
		"Content-Type":        "application/json",
		"Content-Encoding":    "br",
		"Content-Language":    "ja",
		"Content-Location":    "/data.json",
		"Content-Disposition": "attachment; filename=data.json",
		"ETag":                `"abc"`,
		"Last-Modified":       "Mon, 01 Jan 2001 00:00:00 GMT",
		"Content-MD5":         "Q2hlY2sgSW50ZWdyaXR5IQ==",
		"Digest":              "sha-256=X48E9qOokqqrvdts8nOJRJN3OWDUoyWxBf7kbu9DBPE=",
		"Content-Digest":      "sha-256=:X48E9qOokqqrvdts8nOJRJN3OWDUoyWxBf7kbu9DBPE=:",
		"Repr-Digest":         "sha-256=:X48E9qOokqqrvdts8nOJRJN3OWDUoyWxBf7kbu9DBPE=:",
	}

	testCases := []struct {
		caseName        string
		status          int
		reqHeaders      map[string][]string
		rawHeaderNames  bool
		respHeaders     map[string]string
		wantBody        string
		wantContentType string
		// wantHeaders are checked on every request, or only the second for a page marked missing.
		wantHeaders map[string]string
		wantMissing bool
	}{
		{caseName: "If-Modified-Since", status: 404, reqHeaders: map[string][]string{"If-Modified-Since": {"Fri, 01 Jan 2100 00:00:00 GMT"}}, wantBody: customBody},
		{caseName: "If-None-Match", status: 404, reqHeaders: map[string][]string{"If-None-Match": {`"a"`, `"b"`}}, wantBody: customBody},
		{caseName: "Range", status: 404, reqHeaders: map[string][]string{"Range": {"bytes=0-5"}}, wantBody: customBody},
		{caseName: "If-Range", status: 404, reqHeaders: map[string][]string{"Range": {"bytes=0-5"}, "If-Range": {"Fri, 01 Jan 2100 00:00:00 GMT"}}, wantBody: customBody},
		{caseName: "If-Match", status: 404, reqHeaders: map[string][]string{"If-Match": {`"a"`, `"b"`}}, wantBody: customBody},
		{caseName: "If-Unmodified-Since", status: 404, reqHeaders: map[string][]string{"If-Unmodified-Since": {"Mon, 01 Jan 2001 00:00:00 GMT"}}, wantBody: customBody},
		{
			caseName: "header names not normalized",
			status:   404,
			reqHeaders: map[string][]string{
				"if-modified-since":   {"Fri, 01 Jan 2100 00:00:00 GMT"},
				"if-unmodified-since": {"Mon, 01 Jan 2001 00:00:00 GMT"},
				"if-none-match":       {"*"},
				"IF-MATCH":            {`"a"`, `"b"`},
				"range":               {"bytes=0-5"},
			},
			rawHeaderNames: true,
			wantBody:       customBody,
		},
		{caseName: "Accept-Encoding", status: 418, reqHeaders: map[string][]string{"Accept-Encoding": {"gzip, br"}}, wantBody: "Custom compressible page"},
		{
			caseName:        "upstream entity headers on custom page",
			status:          404,
			respHeaders:     upstreamEntityHeaders,
			wantBody:        customBody,
			wantContentType: "text/html; charset=utf-8",
		},
		{
			caseName:        "upstream entity headers on default page",
			status:          503,
			respHeaders:     upstreamEntityHeaders,
			wantBody:        defaultBody,
			wantContentType: "text/html; charset=utf-8",
		},
		{
			caseName:    "Content-Range on 416",
			status:      416,
			respHeaders: map[string]string{"Content-Range": "bytes */100"},
			wantBody:    customBody,
			wantHeaders: map[string]string{"Content-Range": "bytes */100"},
		},
		{
			caseName:    "page not served",
			status:      401,
			respHeaders: map[string]string{"WWW-Authenticate": `Basic realm="x"`},
			wantBody:    "<!DOCTYPE html><html><head><title>401 Unauthorized",
			wantHeaders: map[string]string{"WWW-Authenticate": `Basic realm="x"`},
			wantMissing: true,
		},
		{caseName: "page redirected", status: 410, wantBody: "<!DOCTYPE html><html><head><title>410 Gone", wantMissing: true},
		{caseName: "page not found", status: 400, wantBody: "<!DOCTYPE html><html><head><title>400 Bad Request", wantMissing: true},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			errorPages := NewErrorPages("", map[string]string{
				"root": "testdata/public",
				"400":  "/err/400.html",
				"401":  "/err/",
				"404":  "/err/404.html",
				"410":  "/err",
				"416":  "/err/404.html",
				"418":  "/err/compressible.html",
			})
			for n := range 2 {
				ctx := &fasthttp.RequestCtx{}
				ctx.Init(&fasthttp.Request{}, nil, log)
				ctx.Request.SetRequestURI("/missing")
				if tc.rawHeaderNames {
					ctx.Request.Header.DisableNormalizing()
				}
				for k, vs := range tc.reqHeaders {
					for _, v := range vs {
						ctx.Request.Header.Add(k, v)
					}
				}
				ctx.Response.SetStatusCode(tc.status)
				for k, v := range tc.respHeaders {
					ctx.Response.Header.Set(k, v)
				}
				errorPages.Handle(ctx)

				if got := ctx.Response.StatusCode(); got != tc.status {
					t.Errorf("statusCode got %d; want %d", got, tc.status)
				}
				if got := string(ctx.Response.Body()); !strings.HasPrefix(got, tc.wantBody) {
					t.Errorf("body got %s; want prefix %s", got, tc.wantBody)
				}
				if tc.wantContentType != "" {
					if got := string(ctx.Response.Header.ContentType()); got != tc.wantContentType {
						t.Errorf("Content-Type got %s; want %s", got, tc.wantContentType)
					}
				}
				for k, v := range tc.respHeaders {
					if _, ok := tc.wantHeaders[k]; !ok && string(ctx.Response.Header.Peek(k)) == v {
						t.Errorf("upstream %s kept", k)
					}
				}
				for _, k := range []string{"Content-Encoding", "Content-Language", "Content-Location", "Content-Disposition", "ETag", "Location"} {
					if got := ctx.Response.Header.Peek(k); len(got) > 0 {
						t.Errorf("%s got %s; want none", k, got)
					}
				}
				if n == 1 || !tc.wantMissing {
					for k, v := range tc.wantHeaders {
						if got := string(ctx.Response.Header.Peek(k)); got != v {
							t.Errorf("%s got %s; want %s", k, got, v)
						}
					}
				}
				for k, vs := range tc.reqHeaders {
					var got []string
					for _, v := range ctx.Request.Header.PeekAll(k) {
						got = append(got, string(v))
					}
					if !slices.Equal(got, vs) {
						t.Errorf("request %s got %q; want %q", k, got, vs)
					}
				}
			}
			if got := errorPages.missing[tc.status-errorPagesStatusOffset].Load(); got != tc.wantMissing {
				t.Errorf("missing got %v; want %v", got, tc.wantMissing)
			}
		})
	}
}

// A client-sent Trailer must not keep the restored headers from being stripped again.
func TestErrorPages_RequestTrailer(t *testing.T) {
	log, err := logger.NewLoggerWriter(config.Log{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	testCases := []struct {
		caseName string
		value    string
	}{
		{caseName: "If-Modified-Since", value: "Fri, 01 Jan 2100 00:00:00 GMT"},
		{caseName: "If-Match", value: `"a"`},
		{caseName: "If-Unmodified-Since", value: "Mon, 01 Jan 2001 00:00:00 GMT"},
	}
	for _, tc := range testCases {
		for _, rawHeaderNames := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s rawHeaderNames=%v", tc.caseName, rawHeaderNames), func(t *testing.T) {
				errorPages := NewErrorPages("testdata/public", map[string]string{"404": "/err/404.html"})
				ctx := &fasthttp.RequestCtx{}
				ctx.Init(&fasthttp.Request{}, nil, log)
				if rawHeaderNames {
					ctx.Request.Header.DisableNormalizing()
				}
				req := fmt.Sprintf("GET /missing HTTP/1.1\r\nHost: localhost\r\nTrailer: %[1]s\r\n%[1]s: %[2]s\r\n\r\n", tc.caseName, tc.value)
				if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(req))); err != nil {
					t.Fatal(err)
				}
				for n := range 3 {
					ctx.Response.Reset()
					ctx.Response.SetStatusCode(http.StatusNotFound)
					errorPages.Handle(ctx)

					if got := string(ctx.Response.Body()); !strings.HasPrefix(got, "Custom 404 Not Found") {
						t.Errorf("pass %d: body got %s; want custom page", n, got)
					}
				}
				if errorPages.missing[http.StatusNotFound-errorPagesStatusOffset].Load() {
					t.Error("page marked missing")
				}
			})
		}
	}
}

// A Trailer set by a filter moves the headers it names to the trailer section, where FS still reads them.
func TestErrorPages_LocalTrailer(t *testing.T) {
	log, err := logger.NewLoggerWriter(config.Log{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	testCases := []struct {
		caseName       string
		name           string
		values         []string
		rawHeaderNames bool
	}{
		{caseName: "If-Modified-Since", name: "If-Modified-Since", values: []string{"Fri, 01 Jan 2100 00:00:00 GMT"}},
		{caseName: "If-Match", name: "If-Match", values: []string{`"a"`, `"b"`}},
		{caseName: "If-Unmodified-Since", name: "If-Unmodified-Since", values: []string{"Mon, 01 Jan 2001 00:00:00 GMT"}},
		{caseName: "raw If-Modified-Since", name: "If-Modified-Since", values: []string{"Fri, 01 Jan 2100 00:00:00 GMT"}, rawHeaderNames: true},
		{caseName: "raw If-Match", name: "If-Match", values: []string{`"a"`, `"b"`}, rawHeaderNames: true},
		{caseName: "raw If-Unmodified-Since", name: "If-Unmodified-Since", values: []string{"Mon, 01 Jan 2001 00:00:00 GMT"}, rawHeaderNames: true},
		{caseName: "raw lowercase", name: "if-match", values: []string{`"a"`, `"b"`}, rawHeaderNames: true},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			errorPages := NewErrorPages("testdata/public", map[string]string{"404": "/err/404.html"})
			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&fasthttp.Request{}, nil, log)
			if tc.rawHeaderNames {
				ctx.Request.Header.DisableNormalizing()
			}
			ctx.Request.SetRequestURI("/missing")
			for _, v := range tc.values {
				ctx.Request.Header.Add(tc.name, v)
			}
			ctx.Request.Header.Set("Trailer", tc.name)
			want := ctx.Request.Header.String() + string(ctx.Request.Header.TrailerHeader())
			for n := range 3 {
				ctx.Response.Reset()
				ctx.Response.SetStatusCode(http.StatusNotFound)
				errorPages.Handle(ctx)

				if got := string(ctx.Response.Body()); !strings.HasPrefix(got, "Custom 404 Not Found") {
					t.Errorf("pass %d: body got %s; want custom page", n, got)
				}
				if got := ctx.Request.Header.String() + string(ctx.Request.Header.TrailerHeader()); got != want {
					t.Errorf("pass %d: request header got %q; want %q", n, got, want)
				}
			}
			if errorPages.missing[http.StatusNotFound-errorPagesStatusOffset].Load() {
				t.Error("page marked missing")
			}
		})
	}
}

func TestErrorPages_Host(t *testing.T) {
	log, err := logger.NewLoggerWriter(config.Log{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	testCases := []struct {
		caseName string
		host     string
	}{
		{caseName: "valid", host: "example.com:8080"},
		{caseName: "empty", host: ""},
		{caseName: "invalid userinfo", host: "a<b@c"},
		{caseName: "space in userinfo", host: "a b@c"},
		{caseName: "invalid host", host: "[::1"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			errorPages := NewErrorPages("testdata/public", map[string]string{"400": "/err/404.html"})
			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&fasthttp.Request{}, nil, log)
			ctx.Request.Header.SetHost(tc.host)
			ctx.Request.SetRequestURI("/missing?a=b")
			ctx.Response.SetStatusCode(http.StatusBadRequest)
			errorPages.Handle(ctx)

			if got := string(ctx.Response.Body()); !strings.HasPrefix(got, "Custom 404 Not Found") {
				t.Errorf("body got %s; want custom page", got)
			}
			if errorPages.missing[http.StatusBadRequest-errorPagesStatusOffset].Load() {
				t.Error("page marked missing")
			}
			if got := string(ctx.Request.Header.Host()); got != tc.host {
				t.Errorf("Host got %q; want %q", got, tc.host)
			}
			if got := string(ctx.Request.RequestURI()); got != "/missing?a=b" {
				t.Errorf("RequestURI got %q; want %q", got, "/missing?a=b")
			}
		})
	}
}
