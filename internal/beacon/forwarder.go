package beacon

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Result labels for forwarded beacons.
const (
	ResultForwarded     = "forwarded"
	ResultQueueFull     = "queue_full"
	ResultUpstreamError = "upstream_error"
)

// Forwarder posts beacons to the collector asynchronously, so the ext_proc
// stream can answer the browser at once and never waits on the collector.
type Forwarder struct {
	url    string
	client *http.Client
	queue  chan []byte
	log    *slog.Logger
	count  func(result string)
	wg     sync.WaitGroup
}

// NewForwarder starts workers that POST to url. count is called once per
// beacon with a Result* label.
func NewForwarder(url string, queueSize, workers int, timeout time.Duration, log *slog.Logger, count func(string)) *Forwarder {
	f := &Forwarder{
		url:    url,
		client: &http.Client{Timeout: timeout},
		queue:  make(chan []byte, queueSize),
		log:    log,
		count:  count,
	}
	for range workers {
		f.wg.Add(1)
		go f.worker()
	}
	return f
}

// Enqueue hands a beacon over; it never blocks and drops when the queue is full.
func (f *Forwarder) Enqueue(b []byte) {
	select {
	case f.queue <- b:
	default:
		f.count(ResultQueueFull)
	}
}

// Close stops accepting beacons and waits for the queue to drain or ctx to end.
func (f *Forwarder) Close(ctx context.Context) {
	close(f.queue)
	done := make(chan struct{})
	go func() { f.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (f *Forwarder) worker() {
	defer f.wg.Done()
	for b := range f.queue {
		if err := f.post(b); err != nil {
			f.count(ResultUpstreamError)
			f.log.Warn("forward beacon", "err", err)
			continue
		}
		f.count(ResultForwarded)
	}
}

func (f *Forwarder) post(b []byte) error {
	req, err := http.NewRequest(http.MethodPost, f.url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("collector returned %s", resp.Status)
	}
	return nil
}
