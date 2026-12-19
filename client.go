package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const admissionTimeout = time.Second
const workerCooldown = 5 * time.Second
const wakeCooldown = time.Minute
const workerKeepAlive = 30 * time.Second
const expectContinueTimeout = 30 * time.Second

var errBusy = errors.New("worker busy")
var errUnavailable = errors.New("worker unavailable")

var remoteClient = &http.Client{Transport: &http.Transport{
	DialContext:           (&net.Dialer{Timeout: admissionTimeout, KeepAlive: workerKeepAlive}).DialContext,
	ExpectContinueTimeout: expectContinueTimeout,
	DisableCompression:    true,
}, CheckRedirect: func(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}}

func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return fmt.Errorf("invalid worker URL %q", raw)
	}
	return nil
}

type remoteWorker struct {
	url  string
	wake func(string)

	mu         sync.Mutex
	retryAt    time.Time
	wakeAt     time.Time
	probing    bool
	mismatches map[string]struct{}
}

type attempt uint8

const (
	attemptDenied attempt = iota
	attemptJob
	attemptProbe
)

type admission uint8

const (
	admitCanceled admission = iota
	admitReached
	admitFailed
)

// admit lets only one job probe the worker after an outage.
func (w *remoteWorker) admit(toolchain string) attempt {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, mismatch := w.mismatches[toolchain]; mismatch || w.probing || time.Now().Before(w.retryAt) {
		return attemptDenied
	}
	if w.retryAt.IsZero() {
		return attemptJob
	}
	w.probing = true
	return attemptProbe
}

func (w *remoteWorker) settle(mode attempt, a admission) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if mode == attemptProbe {
		w.probing = false
	}
	switch a {
	case admitReached:
		w.retryAt = time.Time{}
	case admitFailed:
		now := time.Now()
		w.retryAt = now.Add(workerCooldown)
		if w.wake != nil && !now.Before(w.wakeAt) {
			// Reserve the wake before parallel failures can send another.
			w.wakeAt = now.Add(wakeCooldown)
			go w.wake(w.url)
		}
	}
}

func (w *remoteWorker) sendJob(ctx context.Context, j job, snap *snapshot) (result, error) {
	mode := w.admit(j.Toolchain)
	if mode == attemptDenied {
		return result{}, errUnavailable
	}
	// The 100 Continue and final response can both complete a probe.
	var once sync.Once
	settle := func(a admission) {
		if mode == attemptProbe || a == admitFailed {
			once.Do(func() { w.settle(mode, a) })
		}
	}
	defer settle(admitCanceled)

	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Bound admission, not compilation. Never retry after a worker admits us.
	var admitted atomic.Bool
	// Expire before ExpectContinueTimeout can send an unaccepted body.
	timer := time.AfterFunc(admissionTimeout, cancel)
	defer timer.Stop()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got100Continue: func() {
		admitted.Store(true)
		timer.Stop()
		settle(admitReached)
	}})
	meta, err := json.Marshal(j)
	if err != nil {
		return result{}, err
	}
	if len(meta) > maxJob {
		return result{}, errors.New("compile command exceeds 1 MiB")
	}
	prefix := binary.BigEndian.AppendUint32(nil, uint32(len(meta)))
	payload, writer := io.Pipe()
	defer payload.Close()
	stream := struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(prefix), bytes.NewReader(meta), bytes.NewReader(snap.manifest), payload), payload}
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(w.url, "/")+"/compile", stream)
	if err != nil {
		return result{}, err
	}
	req.Header.Set("X-CC-Protocol", protocolVersion)
	req.Header.Set("Expect", "100-continue")
	if token := os.Getenv("CC_SERV_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := remoteClient.Do(req)
	if err != nil {
		if admitted.Load() || parent.Err() != nil {
			return result{}, err
		}
		settle(admitFailed)
		return result{}, fmt.Errorf("%w: %s: %v", errUnavailable, w.url, err)
	}
	settle(admitReached)
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests && !admitted.Load() {
		return result{}, errBusy
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxHTTPError))
		return result{}, fmt.Errorf("%s: %s: %s", w.url, resp.Status, strings.TrimSpace(string(msg)))
	}

	dec := json.NewDecoder(io.LimitReader(resp.Body, maxResult))
	var reply transferReply
	if err := dec.Decode(&reply); err != nil {
		return result{}, err
	}
	if reply.Result != nil {
		return w.unpack(j.Toolchain, *reply.Result)
	}
	// The worker may return an error before reading the whole payload.
	go func() {
		writer.CloseWithError(snap.write(ctx, writer, reply.Missing))
	}()
	var final transferReply
	if err := dec.Decode(&final); err != nil {
		return result{}, err
	}
	if final.Result == nil {
		return result{}, errors.New("worker did not return a compile result")
	}
	return w.unpack(j.Toolchain, *final.Result)
}

func (w *remoteWorker) unpack(toolchain string, reply wireResult) (result, error) {
	if reply.Error != errToolchain.Error() {
		return reply.unpack()
	}

	w.mu.Lock()
	if w.mismatches == nil {
		w.mismatches = make(map[string]struct{})
	}
	w.mismatches[toolchain] = struct{}{}
	w.mu.Unlock()
	return result{}, fmt.Errorf("%w: %s: %w", errUnavailable, w.url, errToolchain)
}

func launch(ctx context.Context, args []string) (int, error) {
	dir, err := os.Getwd()
	if err != nil {
		return 1, err
	}
	inv := invocation{Dir: dir, Args: args, Env: os.Environ()}
	data, err := json.Marshal(inv)
	if err != nil {
		return 1, err
	}
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath())
		},
	}}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://cc-serv/compile", bytes.NewReader(data))
	if err != nil {
		return 1, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 1, fmt.Errorf("user daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxHTTPError))
		return 1, errors.New(strings.TrimSpace(string(msg)))
	}
	var reply wireResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResult)).Decode(&reply); err != nil {
		return 1, err
	}
	out, err := reply.unpack()
	if _, err := os.Stdout.Write(out.Stdout); err != nil {
		return 1, err
	}
	if _, err := os.Stderr.Write(out.Stderr); err != nil {
		return 1, err
	}
	if err != nil {
		return 1, err
	}
	return out.Code, nil
}
