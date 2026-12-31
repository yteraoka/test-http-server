package main

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// --- timeoutHandler ---

func TestTimeoutHandlerRespondsWith503WhenHandlerTimesOut(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("too late"))
	})

	w := httptest.NewRecorder()
	newTimeoutHandler(inner, 50*time.Millisecond).ServeHTTP(w, newRequest(http.MethodGet, "/?sleep=200ms", ""))

	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", w.Code, http.StatusServiceUnavailable)
	}
	if body := w.Body.String(); !strings.Contains(body, "Request timed out") {
		t.Errorf("body %q does not contain 'Request timed out'", body)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}
}

func TestTimeoutHandlerPassesThroughResponse(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test-Header", "test")
		http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "id"})
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("created"))
	})

	w := httptest.NewRecorder()
	newTimeoutHandler(inner, time.Second).ServeHTTP(w, newRequest(http.MethodGet, "/", ""))

	if w.Code != http.StatusCreated {
		t.Errorf("status = %d, want %d", w.Code, http.StatusCreated)
	}
	if got := w.Header().Get("X-Test-Header"); got != "test" {
		t.Errorf("X-Test-Header = %q, want 'test'", got)
	}
	if got := w.Header().Get("Set-Cookie"); !strings.Contains(got, sessionCookieName+"=id") {
		t.Errorf("Set-Cookie = %q, want session cookie", got)
	}
	if body := w.Body.String(); body != "created" {
		t.Errorf("body = %q, want 'created'", body)
	}
}

func TestTimeoutHandlerDefaultsTo200(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})

	w := httptest.NewRecorder()
	newTimeoutHandler(inner, time.Second).ServeHTTP(w, newRequest(http.MethodGet, "/", ""))

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
	}
}

// A streamed response must reach the client while the handler is still
// running, not only after it returns.
func TestTimeoutHandlerDoesNotBufferStreamedResponse(t *testing.T) {
	release := make(chan struct{})
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("first chunk\n"))
		if flusher != nil {
			flusher.Flush()
		}
		<-release
		_, _ = w.Write([]byte("second chunk\n"))
	})

	server := httptest.NewServer(newTimeoutHandler(inner, 10*time.Second))
	defer server.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)

	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("failed to read the first chunk before the handler returned: %v", err)
	}
	if line != "first chunk\n" {
		t.Errorf("first chunk = %q, want 'first chunk\\n'", line)
	}

	close(release)

	restBytes, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("failed to read the rest of the body: %v", err)
	}
	if rest := string(restBytes); rest != "second chunk\n" {
		t.Errorf("rest = %q, want 'second chunk\\n'", rest)
	}
}

// Once the response has started, a late handler must not be overwritten with a 503.
func TestTimeoutHandlerLeavesStartedResponseAlone(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("partial"))
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte("ignored"))
	})

	server := httptest.NewServer(newTimeoutHandler(inner, 50*time.Millisecond))
	defer server.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}
	if body := string(bodyBytes); body != "partial" {
		t.Errorf("body = %q, want 'partial'", body)
	}
}

func TestTimeoutHandlerPropagatesHandlerPanic(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})

	defer func() {
		if p := recover(); p != "boom" {
			t.Errorf("recovered %v, want 'boom'", p)
		}
	}()

	w := httptest.NewRecorder()
	newTimeoutHandler(inner, time.Second).ServeHTTP(w, newRequest(http.MethodGet, "/", ""))
}
