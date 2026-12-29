package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// leadgenDown points the bridge at an address where nothing listens yet.
func leadgenDown(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	t.Setenv("APP_URL", "http://"+address)
	every := webhookRetryEvery
	webhookRetryEvery = 10 * time.Millisecond
	t.Cleanup(func() { webhookRetryEvery = every })
	return address
}

func TestMessagesSentDuringADeployArriveInOrder(t *testing.T) {
	address := leadgenDown(t)
	arrived := make(chan string, 3)
	var done sync.WaitGroup
	done.Add(3)
	for _, text := range []string{"/start", "details", "/ready"} {
		webhookQueue <- func() {
			defer done.Done()
			if err := postJSON("/hook", text, time.Now().Add(5*time.Second)); err != nil {
				t.Error(err)
			}
		}
	}
	time.Sleep(50 * time.Millisecond)

	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		arrived <- strings.Trim(string(body), `"`)
	})}
	go server.Serve(listener)
	defer server.Close()
	done.Wait()
	close(arrived)
	var got []string
	for text := range arrived {
		got = append(got, text)
	}
	if strings.Join(got, " ") != "/start details /ready" {
		t.Fatalf("got %v", got)
	}
}

func TestAMessageIsGivenUpWhenLeadgenStaysDown(t *testing.T) {
	leadgenDown(t)
	started := time.Now()
	if err := postJSON("/hook", "hi", started.Add(50*time.Millisecond)); err == nil {
		t.Fatal("expected an error")
	}
	if waited := time.Since(started); waited > time.Second {
		t.Fatalf("waited %v", waited)
	}
}

func TestAMessageLeadgenMayHaveIsNotSentTwice(t *testing.T) {
	leadgenDown(t)
	for name, answer := range map[string]http.HandlerFunc{
		"refused": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"cut off": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				answer(w, r)
			}))
			defer server.Close()
			t.Setenv("APP_URL", server.URL)
			if err := postJSON("/hook", "hi", time.Now().Add(time.Second)); err == nil {
				t.Fatal("expected an error")
			}
			if sent := calls.Load(); sent != 1 {
				t.Fatalf("sent %d times", sent)
			}
		})
	}
}

func TestAMissingHostNeverArrives(t *testing.T) {
	// Docker forgets the container's name while a deploy replaces it.
	if err := postOnce("http://leadgen.invalid/hook", nil); !neverArrived(err) {
		t.Fatalf("got %v", err)
	}
}
