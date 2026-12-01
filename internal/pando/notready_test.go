package pando

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// notReadyThen fails n times with text, as a model server that is still
// loading or not yet listening, then answers a line.
func notReadyThen(n int, text string, calls *int) func(context.Context, string, string) (string, CallUsage, error) {
	return func(context.Context, string, string) (string, CallUsage, error) {
		*calls++
		if *calls <= n {
			return "", CallUsage{}, &CallError{Msg: text, Detail: text, Ran: true}
		}
		return "a short line", CallUsage{Stop: "stop"}, nil
	}
}

func fastNotReady(t *testing.T) {
	old := NotReadyStep
	NotReadyStep = time.Millisecond
	t.Cleanup(func() { NotReadyStep = old })
}

// A server that is loading its model, or not listening yet, is waited
// for on the same node. The waits are not model calls and not failures.
func TestANotReadyServerIsWaitedForOnTheSameNode(t *testing.T) {
	fastNotReady(t)
	for _, text := range []string{
		`the model server answered HTTP 503: {"error":{"message":"Loading model","type":"unavailable_error","code":503}}`,
		"could not reach the model server at http://127.0.0.1:8091/v1/chat/completions",
		"dial tcp 127.0.0.1:8091: connect: connection refused",
		`the model server answered HTTP 503: {"error":"llm server loading model"}`,
	} {
		calls := 0
		m := &ModelSummarizer{Call: notReadyThen(2, text, &calls), NotReadyWait: time.Minute}
		line, err := m.Compress(context.Background(), Message{I: 0, Text: strings.Repeat("word ", 200)}, 100)
		if err != nil || line != "a short line" || calls != 3 || m.CallsMade() != 1 {
			t.Errorf("%s: line %q err %v calls %d made %d", text, line, err, calls, m.CallsMade())
		}
	}
}

// The wait is bounded: past NotReadyWait the call fails as before. With
// no wait set, as for a tend that is not a long run, it fails at once.
func TestTheNotReadyWaitIsBounded(t *testing.T) {
	fastNotReady(t)
	calls := 0
	m := &ModelSummarizer{Call: notReadyThen(1000, "could not reach the model server at x", &calls), NotReadyWait: 20 * time.Millisecond}
	if _, err := m.Compress(context.Background(), Message{I: 0, Text: strings.Repeat("word ", 200)}, 100); err == nil || calls < 2 {
		t.Fatalf("err %v after %d calls", err, calls)
	}
	calls = 0
	m = &ModelSummarizer{Call: notReadyThen(1, "could not reach the model server at x", &calls)}
	if _, err := m.Compress(context.Background(), Message{I: 0, Text: strings.Repeat("word ", 200)}, 100); err == nil || calls != 1 {
		t.Fatalf("with no wait: err %v after %d calls", err, calls)
	}
	// Another 503 is not a server that loads: it fails at once.
	calls = 0
	m = &ModelSummarizer{Call: notReadyThen(1, "the model server answered HTTP 503: overloaded", &calls), NotReadyWait: time.Minute}
	if _, err := m.Compress(context.Background(), Message{I: 0, Text: strings.Repeat("word ", 200)}, 100); err == nil || calls != 1 {
		t.Fatalf("a plain 503: err %v after %d calls", err, calls)
	}
}

// A stop ends the wait at once.
func TestAStopEndsTheNotReadyWait(t *testing.T) {
	old := NotReadyStep
	NotReadyStep = time.Hour
	t.Cleanup(func() { NotReadyStep = old })
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	m := &ModelSummarizer{Call: notReadyThen(1000, "could not reach the model server at x", &calls), NotReadyWait: 10 * time.Hour}
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	start := time.Now()
	if _, err := m.Compress(ctx, Message{I: 0, Text: strings.Repeat("word ", 200)}, 100); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
}

// Concurrent SetNotReadyWait and Compress calls must not race on NotReadyWait.
func TestSetNotReadyWaitIsRaceFree(t *testing.T) {
	fastNotReady(t)
	var calls atomic.Int32
	m := &ModelSummarizer{
		NotReadyWait: time.Second,
		Call: func(context.Context, string, string) (string, CallUsage, error) {
			if calls.Add(1)%3 == 1 {
				return "", CallUsage{}, &CallError{
					Msg:    "could not reach the model server at http://127.0.0.1:8091/v1/chat/completions",
					Detail: "connection refused",
					Ran:    true,
				}
			}
			return "a short line", CallUsage{Stop: "stop"}, nil
		},
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				if i%2 == 0 {
					m.SetNotReadyWait(time.Second)
				} else {
					m.SetNotReadyWait(50 * time.Millisecond)
				}
			}
		}
	}()
	const workers = 6
	var runWG sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		runWG.Add(1)
		go func(id int64) {
			defer runWG.Done()
			for j := 0; j < 4; j++ {
				if _, err := m.Compress(context.Background(), Message{I: id*10 + int64(j), Text: strings.Repeat("word ", 200)}, 100); err != nil {
					errs <- err
					return
				}
			}
		}(int64(w))
	}
	runWG.Wait()
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Compress failed under concurrent SetNotReadyWait: %v", err)
	}
}
