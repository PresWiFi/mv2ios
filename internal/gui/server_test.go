package gui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGuard(t *testing.T) {
	s := &server{token: "secret"}
	h := s.guard(map[string]bool{"127.0.0.1:5000": true}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for _, c := range []struct {
		host, token, cookie, origin string
		want                        int
	}{
		{"127.0.0.1:5000", "secret", "", "", 200},
		{"127.0.0.1:5000", "", "secret", "http://127.0.0.1:5000", 200},
		{"127.0.0.1:5000", "", "", "", 403},
		{"127.0.0.1:5000", "wrong", "secret", "", 403},
		{"evil.example:5000", "secret", "", "", 403},
		{"127.0.0.1:5000", "", "secret", "http://evil.example", 403},
		{"127.0.0.1:5000", "", "secret", "null", 403},
	} {
		r := httptest.NewRequest("POST", "http://"+c.host+"/api/undo?t="+c.token, nil)
		if c.cookie != "" {
			r.AddCookie(&http.Cookie{Name: "mv2ios5000", Value: c.cookie})
		}
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%+v: status %d", c, w.Code)
		}
	}
}

// A page that has fallen behind must still hear that the step ended, and by
// then the next step must be allowed to start.
func TestStalledPageGetsTheEnd(t *testing.T) {
	ch := make(chan event, 2)
	s := &server{subs: map[chan event]struct{}{ch: {}}}
	s.start(httptest.NewRecorder(), "inject", func(context.Context) (any, error) {
		for range 10 {
			s.logf("line")
		}
		return nil, nil
	})
	s.running.Wait()
	<-ch
	if ev := <-ch; ev.Kind != "done" || ev.Job != "inject" || s.job != "" {
		t.Errorf("event = %+v, job = %q", ev, s.job)
	}
}
