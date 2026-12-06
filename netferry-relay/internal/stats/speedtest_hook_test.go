package stats

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSpeedTestHandlerHook(t *testing.T) {
	c := NewCounters()
	rec := httptest.NewRecorder()
	c.handleSpeedTest(rec, httptest.NewRequest("POST", "/speedtest", nil))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "tunnel not connected") {
		t.Fatalf("unset = %d %s", rec.Code, rec.Body)
	}

	c.SetSpeedTestHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) }))
	rec = httptest.NewRecorder()
	c.handleSpeedTest(rec, httptest.NewRequest("POST", "/speedtest", nil))
	if rec.Code != 299 {
		t.Fatalf("set = %d", rec.Code)
	}

	c.SetSpeedTestHandler(nil)
	rec = httptest.NewRecorder()
	c.handleSpeedTest(rec, httptest.NewRequest("POST", "/speedtest", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("cleared = %d", rec.Code)
	}
}
