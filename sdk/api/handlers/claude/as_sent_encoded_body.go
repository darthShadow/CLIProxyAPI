package claude

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// claudeEncodedBodyKey holds, on the Gin context, the client's compressed body
// for a request whose body the handler decoded.
const claudeEncodedBodyKey = "claudeEncodedRequestBody"

type claudeEncodedBody struct {
	decoded  []byte
	raw      []byte
	encoding string
}

// readClaudeRequestBody reads the body as handlers.ReadRequestBody does, with
// its decoded-size cap. For a body it decoded, it also keeps the client's
// compressed bytes and Content-Encoding, which the as-sent path forwards
// unchanged; classification and routing read the decoded body.
func readClaudeRequestBody(c *gin.Context) ([]byte, error) {
	if c == nil || c.Request == nil {
		return handlers.ReadRequestBody(c)
	}
	encoding := strings.TrimSpace(c.Request.Header.Get("Content-Encoding"))
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return handlers.ReadRequestBody(c)
	}
	raw, errRaw := handlers.ReadRawRequestBody(c)
	if errRaw != nil {
		return nil, errRaw
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))
	c.Request.ContentLength = int64(len(raw))
	decoded, errDecode := handlers.ReadRequestBody(c)
	if errDecode != nil {
		return nil, errDecode
	}
	// ReadRequestBody drops Content-Encoding only after it decoded the body.
	if c.Request.Header.Get("Content-Encoding") == "" && singleGzipMember(raw, decoded, encoding) {
		c.Set(claudeEncodedBodyKey, claudeEncodedBody{decoded: decoded, raw: raw, encoding: encoding})
	}
	return decoded, nil
}

// singleGzipMember reports whether raw is one gzip member, with nothing after
// it, that decodes to decoded, under a single gzip coding. Only such bytes are
// forwarded as sent: several members, trailing bytes, a list of codings, or
// another codec could decode differently upstream than the body the proxy
// read, so those go upstream decoded.
func singleGzipMember(raw, decoded []byte, encoding string) bool {
	if !strings.EqualFold(encoding, "gzip") && !strings.EqualFold(encoding, "x-gzip") {
		return false
	}
	source := bytes.NewReader(raw)
	reader, errReader := gzip.NewReader(source)
	if errReader != nil {
		return false
	}
	reader.Multistream(false)
	member, errRead := io.ReadAll(io.LimitReader(reader, int64(len(decoded))+1))
	// bytes.Reader is an io.ByteReader, so the decoder reads no byte past the
	// member's trailer and Len counts what follows it.
	return errRead == nil && source.Len() == 0 && bytes.Equal(member, decoded)
}

// claudeRequestContext is the parent context of an upstream call: background,
// carrying the client's compressed body when readClaudeRequestBody kept one.
func claudeRequestContext(c *gin.Context) context.Context {
	ctx := context.Background()
	if c == nil {
		return ctx
	}
	if value, ok := c.Get(claudeEncodedBodyKey); ok {
		if body, okBody := value.(claudeEncodedBody); okBody {
			return cliproxyexecutor.WithEncodedRequestBody(ctx, body.decoded, body.raw, body.encoding)
		}
	}
	return ctx
}
