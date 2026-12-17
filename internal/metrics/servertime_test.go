package metrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A client clock ahead of Prometheus' by more than the 5m lookback pinned
// every instant query past the newest sample, and the whole cluster read as
// unmeasured. The run is pinned to the server's time() instead, asked without
// a time parameter so the server evaluates it at its own now.
func TestServerTimeIsPrometheusClockNotOurs(t *testing.T) {
	var sentTime []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		sentTime = append(sentTime, q.Get("time"))
		w.Header().Set("Content-Type", "application/json")
		if q.Get("query") == "time()" {
			w.Write([]byte(`{"status":"success","data":{"resultType":"scalar","result":[1700000000.123,"1700000000.123"]}}`))
			return
		}
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer srv.Close()
	p := NewProm(srv.URL)
	at, err := p.ServerTime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := time.UnixMilli(1700000000123); !at.Equal(want) {
		t.Fatalf("ServerTime = %v, want %v", at, want)
	}
	if sentTime[0] != "" {
		t.Errorf("time() was sent with time=%q: it must be evaluated at the server's now", sentTime[0])
	}
	p.Now = at
	if _, err := p.instantQuery(context.Background(), "up"); err != nil {
		t.Fatal(err)
	}
	if got := sentTime[len(sentTime)-1]; got != "1700000000.123" {
		t.Errorf("instant query pinned to time=%q, not the server's 1700000000.123", got)
	}
}

func TestServerTimeRefusesAnythingButAScalar(t *testing.T) {
	for _, body := range []string{
		`{"status":"success","data":{"resultType":"vector","result":[]}}`,
		`{"status":"error","error":"bad"}`,
		`not json`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
		if at, err := NewProm(srv.URL).ServerTime(context.Background()); err == nil {
			t.Errorf("%s: got %v, want an error", body, at)
		}
		srv.Close()
	}
}
