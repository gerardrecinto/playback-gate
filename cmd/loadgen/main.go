// loadgen drives a running playback-gate with a read-heavy mix and prints
// throughput and latency percentiles. It seeds its own users and titles.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"
)

func main() {
	base := flag.String("url", "http://localhost:8080", "server base URL")
	conc := flag.Int("c", 64, "concurrent workers")
	dur := flag.Duration("d", 10*time.Second, "test duration")
	users := flag.Int("users", 1000, "distinct users")
	writePct := flag.Int("write-pct", 10, "percent of requests that post a playback event")
	flag.Parse()
	admin := os.Getenv("ADMIN_KEY")

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: *conc, MaxConnsPerHost: *conc}}
	put := func(path, body string) {
		req, _ := http.NewRequest("PUT", *base+path, bytes.NewBufferString(body))
		req.Header.Set("X-Admin-Key", admin)
		resp, err := client.Do(req)
		if err != nil || resp.StatusCode != 204 {
			fmt.Fprintln(os.Stderr, "seed failed (is ADMIN_KEY set and the server up?)", err)
			os.Exit(1)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	put("/v1/admin/titles", `{"id":"film-1","tier":"standard"}`)
	exp := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	for i := 0; i < *users; i++ {
		put("/v1/admin/subscriptions", fmt.Sprintf(`{"user_id":"user-%d","plan":"premium","expires_at":"%s"}`, i, exp))
	}

	var mu sync.Mutex
	var lat []time.Duration
	codes := map[int]int{}
	errs := map[string]int{}
	var wg sync.WaitGroup
	stop := time.Now().Add(*dur)
	start := time.Now()
	for w := 0; w < *conc; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make([]time.Duration, 0, 4096)
			lc := map[int]int{}
			for n := 0; time.Now().Before(stop); n++ {
				u := rand.IntN(*users)
				t0 := time.Now()
				var resp *http.Response
				var err error
				if rand.IntN(100) < *writePct {
					body := fmt.Sprintf(`{"id":"w%d-%d-%d","user_id":"user-%d","title_id":"film-1","kind":"heartbeat"}`, w, n, t0.UnixNano(), u)
					resp, err = client.Post(*base+"/v1/events", "application/json", bytes.NewBufferString(body))
				} else {
					resp, err = client.Get(fmt.Sprintf("%s/v1/entitlements/user-%d/film-1", *base, u))
				}
				code := 0
				if err != nil {
					mu.Lock()
					errs[err.Error()[max(0, len(err.Error())-60):]]++
					mu.Unlock()
				}
				if err == nil {
					code = resp.StatusCode
					_, _ = io.Copy(io.Discard, resp.Body) // drain so the connection is reused
					resp.Body.Close()
				}
				local = append(local, time.Since(t0))
				lc[code]++
			}
			mu.Lock()
			lat = append(lat, local...)
			for k, v := range lc {
				codes[k] += v
			}
			mu.Unlock()
		}(w)
	}
	wg.Wait()
	el := time.Since(start)
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	p := func(q float64) time.Duration { return lat[int(float64(len(lat)-1)*q)] }
	fmt.Printf("requests %d in %s, %.0f req/s, %d workers\n", len(lat), el.Round(time.Millisecond), float64(len(lat))/el.Seconds(), *conc)
	fmt.Printf("latency p50 %s  p95 %s  p99 %s  max %s\n", p(.5), p(.95), p(.99), lat[len(lat)-1])
	fmt.Printf("status codes %v\n", codes)
	for e, n := range errs {
		fmt.Printf("client error x%d: ...%s\n", n, e)
	}
}
