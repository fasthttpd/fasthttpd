package handler

import (
	"bytes"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"

	"github.com/valyala/bytebufferpool"
	"github.com/valyala/fasthttp"
)

var (
	errorPagesStatusOffset = 400
	errorPagesStatusUntil  = 600
)

// ErrorPages represents a handler that provides custom error pages.
type ErrorPages struct {
	fs fasthttp.RequestHandler
	// errorPaths is indexed by status-errorPagesStatusOffset and read-only after NewErrorPages.
	errorPaths [][]byte
	// missing marks pages that fasthttp.FS did not serve.
	missing []atomic.Bool
}

var _ fasthttp.RequestHandler = (*ErrorPages)(nil).Handle

// NewErrorPages creates a new ErrorPages.
// The statusToPath maps from a http status text to a path of error page.
// A http status text can be contain 'x' as wildcard. (eg. '404', '40x')
// If 'root' is specified in statusToPath, it overrides the default root.
func NewErrorPages(root string, statusToPath map[string]string) *ErrorPages {
	if overrideRoot, ok := statusToPath["root"]; ok {
		root = overrideRoot
	}
	if len(statusToPath) == 0 {
		return &ErrorPages{}
	}
	// No Compress: it writes compressed copies next to the pages, which fails on a read-only root.
	fs := &fasthttp.FS{Root: root}
	n := errorPagesStatusUntil - errorPagesStatusOffset
	errorPaths := make([][]byte, n)
	for i := range errorPaths {
		errorPaths[i] = lookupErrorPath(statusToPath, errorPagesStatusOffset+i)
	}
	return &ErrorPages{
		fs:         fs.NewRequestHandler(),
		errorPaths: errorPaths,
		missing:    make([]atomic.Bool, n),
	}
}

// lookupErrorPath returns the page for status, trying e.g. "404", "40x", "4xx" and "xxx" in order.
func lookupErrorPath(statusToPath map[string]string, status int) []byte {
	sb := []byte(strconv.Itoa(status))
	for l := len(sb); l >= 0; l-- {
		if l < len(sb) {
			sb[l] = 'x'
		}
		if page := statusToPath[string(sb)]; page != "" {
			return []byte(page)
		}
	}
	return nil
}

func (p *ErrorPages) Handle(ctx *fasthttp.RequestCtx) {
	status := ctx.Response.StatusCode()
	if status < errorPagesStatusOffset || status >= errorPagesStatusUntil {
		return
	}
	if p.fs == nil {
		SendDefaultError(ctx)
		return
	}
	i := status - errorPagesStatusOffset
	path := p.errorPaths[i]
	if len(path) == 0 {
		SendDefaultError(ctx)
		return
	}
	if p.missing[i].Load() {
		ctx.Response.SetBody(nil)
		SendDefaultError(ctx)
		return
	}
	p.sendError(ctx, i, path)
}

// fsRequestHeaders can make fasthttp.FS answer other than 200 with the page (#116).
var fsRequestHeaders = [][]byte{
	[]byte(fasthttp.HeaderIfModifiedSince),
	[]byte(fasthttp.HeaderIfUnmodifiedSince),
	[]byte(fasthttp.HeaderIfNoneMatch),
	[]byte(fasthttp.HeaderIfMatch),
	[]byte(fasthttp.HeaderRange),
	[]byte(fasthttp.HeaderIfRange),
}

type headerField struct {
	key, value []byte
}

// takeFSRequestHeaders removes fsRequestHeaders in any case, as FS matches them, and returns them.
func takeFSRequestHeaders(h *fasthttp.RequestHeader) []headerField {
	var names [][]byte
	collect := func(k []byte) {
		isKey := func(name []byte) bool { return bytes.Equal(name, k) }
		isFold := func(name []byte) bool { return bytes.EqualFold(name, k) }
		if slices.ContainsFunc(fsRequestHeaders, isFold) && !slices.ContainsFunc(names, isKey) {
			names = append(names, bytes.Clone(k))
		}
	}
	for k := range h.All() {
		collect(k)
	}
	// All skips fields that a Trailer set by a filter moved to the trailer section, but FS reads them.
	for k := range h.Trailers() {
		collect(k)
	}

	var taken []headerField
	for _, name := range names {
		values := h.PeekAll(string(name))
		if len(values) == 0 {
			// Del would also drop a received trailer, which FS ignores and AddBytesKV cannot restore.
			continue
		}
		for _, v := range values {
			taken = append(taken, headerField{name, bytes.Clone(v)})
		}
		h.DelBytes(name)
	}
	return taken
}

// entityHeaders describe the body of the response that an error page replaces (#120).
var entityHeaders = []string{
	fasthttp.HeaderContentType,
	fasthttp.HeaderContentEncoding,
	fasthttp.HeaderContentLanguage,
	fasthttp.HeaderContentLocation,
	fasthttp.HeaderContentDisposition,
	fasthttp.HeaderETag,
	fasthttp.HeaderLastModified,
	"Content-MD5",
	"Digest",
	"Content-Digest",
	"Repr-Digest",
}

func delEntityHeaders(h *fasthttp.ResponseHeader) {
	for _, k := range entityHeaders {
		h.Del(k)
	}
}

func (p *ErrorPages) sendError(ctx *fasthttp.RequestCtx, i int, path []byte) {
	status := ctx.Response.StatusCode()
	uri := string(ctx.Request.RequestURI())
	// The request may go on to the next route with nextIfNotFound, so every value is restored.
	saved := takeFSRequestHeaders(&ctx.Request.Header)
	host := bytes.Clone(ctx.Request.Header.Host())

	delEntityHeaders(&ctx.Response.Header)
	// The URI is parsed along with Host, and an invalid Host would leave its path empty.
	ctx.Request.Header.SetHost("localhost")
	ctx.Request.SetRequestURIBytes(path)
	p.fs(ctx)
	statusFS := ctx.Response.StatusCode()

	ctx.Request.Header.SetHostBytes(host)
	ctx.Request.SetRequestURI(uri)
	for _, f := range saved {
		ctx.Request.Header.AddBytesKV(f.key, f.value)
	}
	ctx.SetStatusCode(status)

	if statusFS != http.StatusOK {
		p.missing[i].Store(true)
		ctx.Logger().Printf("invalid ErrorPages.fs status %d on %q", statusFS, path)

		// FS redirects a directory path without a trailing slash.
		ctx.Response.Header.Del(fasthttp.HeaderLocation)
		ctx.Response.SetBody(nil)
		SendDefaultError(ctx)
	}
}

var (
	defaultErrorContentType = []byte("text/html; charset=utf-8")
	defaultErrorHtmls       = [][]byte{
		[]byte(`<!DOCTYPE html><html><head><title>`),
		nil,
		[]byte(`</title><style>h1,p { text-align: center; }</style></head><body><h1>`),
		nil,
		[]byte(`</h1></body></html>`),
	}
)

// SendDefaultError sends default error page using ctx.Response.StatusCode().
// It works as fasthttp.RequestHandler.
// If the provided ctx has response body or body stream, it does nothing.
// Otherwise it also clears the entity headers of the replaced response (#120).
func SendDefaultError(ctx *fasthttp.RequestCtx) {
	// Body() would read a body stream to the end, e.g. a streamed proxy response (#113).
	if ctx.Response.IsBodyStream() || len(ctx.Response.Body()) > 0 {
		return
	}

	delEntityHeaders(&ctx.Response.Header)
	status := ctx.Response.StatusCode()
	b := bytebufferpool.Get()
	for _, h := range defaultErrorHtmls {
		if len(h) == 0 {
			b.B = fasthttp.AppendUint(b.B, status)
			b.B = append(b.B, ' ')
			b.B = append(b.B, http.StatusText(status)...)
			continue
		}
		b.B = append(b.B, h...)
	}
	ctx.Response.Header.SetContentTypeBytes(defaultErrorContentType)
	ctx.Response.SetBody(b.B)
	bytebufferpool.Put(b)
}

var _ fasthttp.RequestHandler = SendDefaultError
