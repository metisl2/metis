package testrustack

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"testing"
)

// Observe forwards real Rustack calls while exposing the signed request.
func Observe(t testing.TB, endpoint string, inspect func(*http.Request)) *httputil.ReverseProxy {
	t.Helper()
	target, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	return &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		inspect(r.Out)
		r.SetURL(target)
		r.Out.Host = r.In.Host
	}}
}

// DenyGetPublicKey substitutes an IAM refusal after Rustack served the request.
func DenyGetPublicKey(r *http.Response, message string) error {
	if r.Request.Header.Get("X-Amz-Target") != "TrentService.GetPublicKey" {
		return nil
	}
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("expected Rustack GetPublicKey success before injecting IAM refusal, got HTTP %d", r.StatusCode)
	}
	_, err := io.Copy(io.Discard, r.Body)
	_ = r.Body.Close()
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]string{"__type": "AccessDeniedException", "message": message})
	if err != nil {
		return err
	}
	r.StatusCode, r.Status = http.StatusForbidden, "403 Forbidden"
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	r.Header.Set("Content-Type", "application/x-amz-json-1.1")
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	r.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}
