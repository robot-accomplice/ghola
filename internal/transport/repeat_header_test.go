package transport

import (
	"strings"
	"testing"

	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/valyala/fasthttp"
)

// The --impersonate stack sends each value of a repeated -H, as the
// default stack does, and names the header once in the order list.
// Header.Set kept only the last value.
func TestImpersonateHeadersKeepEachRepeatedValue(t *testing.T) {
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	req.Header.Set("X-D", "1")
	req.Header.Add("X-D", "2")
	for name, set := range map[string]func(*fhttp.Request, *fasthttp.Request){"ordered": orderedHeaders, "plain": plainHeaders} {
		httpReq := &fhttp.Request{}
		set(httpReq, req)
		if got := strings.Join(httpReq.Header.Values("X-D"), ","); got != "1,2" {
			t.Errorf("%s: X-D = %q, want 1,2", name, got)
		}
		n := 0
		for _, h := range httpReq.Header[fhttp.HeaderOrderKey] {
			if h == "x-d" {
				n++
			}
		}
		if name == "ordered" && n != 1 {
			t.Errorf("ordered: x-d is %d times in the order list, want 1", n)
		}
	}
}
