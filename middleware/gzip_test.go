package middleware

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/andybalholm/brotli"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
)

const decompressJSONPayload = `{"ok":true}`

func echoRequestBody(c *gin.Context) {
	defer c.Request.Body.Close()
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		status := http.StatusBadRequest
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			status = http.StatusRequestEntityTooLarge
		}
		c.Status(status)
		return
	}
	c.Status(http.StatusOK)
	_, _ = c.Writer.Write(body)
}

func newDecompressTestEngine() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(DecompressRequestMiddleware())
	r.POST("/echo", echoRequestBody)
	r.GET("/echo", echoRequestBody)
	return r
}

func doEcho(t *testing.T, method, encoding string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/echo", bytes.NewReader(body))
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	rec := httptest.NewRecorder()
	newDecompressTestEngine().ServeHTTP(rec, req)
	return rec
}

func gzipBytes(t *testing.T, p []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(p); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func brotliBytes(t *testing.T, p []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := brotli.NewWriter(&buf)
	if _, err := w.Write(p); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zstdBytes(t *testing.T, p []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	return enc.EncodeAll(p, nil)
}

func TestDecompressRequestMiddleware_PlainJSON(t *testing.T) {
	payload := []byte(decompressJSONPayload)
	rec := doEcho(t, http.MethodPost, "", payload)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.Bytes(); !bytes.Equal(got, payload) {
		t.Fatalf("body = %q, want %q", got, payload)
	}
}

func TestDecompressRequestMiddleware_Gzip(t *testing.T) {
	payload := []byte(decompressJSONPayload)
	rec := doEcho(t, http.MethodPost, "gzip", gzipBytes(t, payload))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.Bytes(); !bytes.Equal(got, payload) {
		t.Fatalf("body = %q, want %q", got, payload)
	}
}

func TestDecompressRequestMiddleware_Brotli(t *testing.T) {
	payload := []byte(decompressJSONPayload)
	rec := doEcho(t, http.MethodPost, "br", brotliBytes(t, payload))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.Bytes(); !bytes.Equal(got, payload) {
		t.Fatalf("body = %q, want %q", got, payload)
	}
}

func TestDecompressRequestMiddleware_Zstd(t *testing.T) {
	payload := []byte(decompressJSONPayload)
	compressed := zstdBytes(t, payload)
	if len(compressed) < 4 || compressed[0] != 0x28 {
		t.Fatalf("compressed payload missing zstd magic, got %x", compressed)
	}
	rec := doEcho(t, http.MethodPost, "zstd", compressed)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.Bytes(); !bytes.Equal(got, payload) {
		t.Fatalf("body = %q, want %q", got, payload)
	}
}

func TestDecompressRequestMiddleware_MalformedZstd(t *testing.T) {
	// '(' is 0x28, the first byte of the zstd magic. A passthrough bug used to
	// feed this to JSON as `invalid character '(' looking for beginning of value`.
	malformed := []byte("(")
	rec := doEcho(t, http.MethodPost, "zstd", malformed)
	if rec.Code == http.StatusOK {
		var v any
		if err := common.Unmarshal(rec.Body.Bytes(), &v); err == nil {
			t.Fatalf("malformed zstd unmarshaled as JSON: %#v", v)
		}
		t.Fatalf("malformed zstd body was returned as %q, want decode failure", rec.Body.Bytes())
	}
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 400 or 413", rec.Code)
	}
}

func TestDecompressRequestMiddleware_OversizedZstd(t *testing.T) {
	prev := constant.MaxRequestBodyMB
	constant.MaxRequestBodyMB = 1
	t.Cleanup(func() { constant.MaxRequestBodyMB = prev })

	plain := bytes.Repeat([]byte("x"), (1<<20)+1024)
	compressed := zstdBytes(t, plain)

	var readErr error
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(DecompressRequestMiddleware())
	r.POST("/echo", func(c *gin.Context) {
		defer c.Request.Body.Close()
		_, readErr = io.ReadAll(c.Request.Body)
		if readErr != nil {
			status := http.StatusBadRequest
			var maxErr *http.MaxBytesError
			if errors.As(readErr, &maxErr) {
				status = http.StatusRequestEntityTooLarge
			}
			c.Status(status)
			return
		}
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/echo", bytes.NewReader(compressed))
	req.Header.Set("Content-Encoding", "zstd")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code == http.StatusOK {
		t.Fatal("oversized zstd body was accepted")
	}
	var maxErr *http.MaxBytesError
	if readErr != nil && errors.As(readErr, &maxErr) {
		return
	}
	if rec.Code == http.StatusBadRequest || rec.Code == http.StatusRequestEntityTooLarge {
		return
	}
	t.Fatalf("status = %d, readErr = %v, want MaxBytesError or 400/413", rec.Code, readErr)
}

func TestDecompressRequestMiddleware_GETSkipsDecompression(t *testing.T) {
	payload := []byte(decompressJSONPayload)
	compressed := zstdBytes(t, payload)
	rec := doEcho(t, http.MethodGet, "zstd", compressed)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.Bytes(); !bytes.Equal(got, compressed) {
		t.Fatalf("GET body was decompressed, got %q", got)
	}
}

func TestDecompressRequestMiddleware_ZstdJSONUnmarshalRegression(t *testing.T) {
	payload := []byte(decompressJSONPayload)
	rec := doEcho(t, http.MethodPost, "zstd", zstdBytes(t, payload))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	var got struct {
		Ok bool `json:"ok"`
	}
	if err := common.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("common.Unmarshal after zstd decode: %v", err)
	}
	if !got.Ok {
		t.Fatal("ok = false, want true")
	}
}
