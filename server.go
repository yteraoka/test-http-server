package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

const (
	defaultMaxBodySize = 20 * 1024 * 1024 // 20MB

	// handlerTimeout is how long a handler may take. When it is up the client
	// gets 503 instead of the closed connection that WriteTimeout alone leaves.
	handlerTimeout = 60 * time.Second
	// writeTimeout is longer than handlerTimeout so the 503 can still be
	// written before the write deadline of the connection.
	writeTimeout = handlerTimeout + 5*time.Second
)

var (
	version           = "unknown"
	commit            = "unknown"
	date              = "unknown"
	debug             = false
	sessionCookieName = "SESSION_ID"
	maxBodySize       int64 = defaultMaxBodySize
)

var sensitiveEnvKeywords = []string{
	"SECRET", "SESSION", "TOKEN", "PASSWORD", "PASSWD", "APIKEY", "API_KEY", "CREDENTIAL", "PRIVATE_KEY",
}

func sleepTime(s string) time.Duration {
	t, err := time.ParseDuration(s)
	if err != nil {
		t = time.Duration(1) * time.Second
	}
	return t
}

func parseStatusCode(s string) int {
	code, err := strconv.Atoi(s)
	if err != nil {
		code = http.StatusOK
	}
	return code
}

func stress(t time.Duration, cores int) {
	done := make(chan struct{})

	if cores == 0 {
		cores = runtime.NumCPU()
	}

	for i := 0; i < cores; i++ {
		go func() {
			for {
				select {
				case <-done:
					return
				default: //nolint:staticcheck // intentional CPU spin for stress testing
				}
			}
		}()
	}

	time.Sleep(t)

	close(done)
}

func getEnv(key, defaultValue string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultValue
}

func isSensitiveEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	for _, kw := range sensitiveEnvKeywords {
		if strings.Contains(upper, kw) {
			return true
		}
	}
	return false
}

func sortedHeaderKeys(headers http.Header) []string {
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func writeRequestInfo(w io.Writer, r *http.Request) {
	_, _ = fmt.Fprintf(w, "\n[Request]\n")
	_, _ = fmt.Fprintf(w, "Method: %s\n", r.Method)
	_, _ = fmt.Fprintf(w, "Host: %s\n", r.Host)
	_, _ = fmt.Fprintf(w, "RequestURI: %s\n", r.RequestURI)
	_, _ = fmt.Fprintf(w, "Proto: %s\n", r.Proto)
	_, _ = fmt.Fprintf(w, "Content-Length: %d\n", r.ContentLength)
	_, _ = fmt.Fprintf(w, "Close: %v\n", r.Close)
	_, _ = fmt.Fprintf(w, "RemoteAddr: %v\n", r.RemoteAddr)
}

func writeHeaders(w io.Writer, headers http.Header) {
	for _, k := range sortedHeaderKeys(headers) {
		_, _ = fmt.Fprintf(w, "%s: %s\n", k, strings.Join(headers[k], ", "))
	}
}

func preProcessLog(r *http.Request, requestId string) {
	log.Debug().Dict("httpRequest", zerolog.Dict().
		Str("requestMethod", r.Method).
		Str("requestUrl", fmt.Sprintf("http://%s%s", r.Host, r.RequestURI)).
		Str("remoteIp", r.RemoteAddr).
		Int64("requestSize", r.ContentLength).
		Str("userAgent", r.Header.Get("User-Agent"))).
		Str("phase","pre").
		Str("requestId", requestId).
		Msg("")
}

func postProcessLog(r *http.Request, requestId string, status int, duration time.Duration) {
	log.Info().Dict("httpRequest", zerolog.Dict().
		Str("requestMethod", r.Method).
		Str("requestUrl", fmt.Sprintf("http://%s%s", r.Host, r.RequestURI)).
		Str("remoteIp", r.RemoteAddr).
		Int64("requestSize", r.ContentLength).
		Str("userAgent", r.Header.Get("User-Agent")).
		Int("status", status).
		Str("latency", fmt.Sprintf("%.3fs", float64(duration.Milliseconds())/1000))).
		Str("phase","post").
		Str("requestId", requestId).
		Msg("")
}

func handler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	requestId, err := uuid.NewRandom()
	if err != nil {
		log.Warn().Err(err).Msg("Failed to generate request ID")
	}
	preProcessLog(r, requestId.String())
	status := innerHandler(w, r, requestId.String())
	postProcessLog(r, requestId.String(), status, time.Since(start))
}

// timeoutHandler runs h and answers 503 when h is still working after d.
//
// WriteTimeout on the http.Server only closes the connection, so the client
// gets nothing at all. http.TimeoutHandler sends the 503, but it buffers the
// response and does not implement http.Flusher, which would stop /stream
// from streaming. This passes writes straight through and supports flushing,
// and only replaces the response while nothing has been written yet.
func timeoutHandler(h http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), d)
		defer cancel()

		tw := &timeoutWriter{ResponseWriter: w}
		done := make(chan struct{})
		panicCh := make(chan any, 1)

		go func() {
			defer func() {
				if p := recover(); p != nil {
					panicCh <- p
				}
			}()
			h.ServeHTTP(tw, r.WithContext(ctx))
			close(done)
		}()

		select {
		case p := <-panicCh:
			panic(p)
		case <-done:
		case <-ctx.Done():
			tw.timeout()
		}
	})
}

// timeoutWriter passes the response through to the client, but after a
// timeout it turns away whatever the handler still writes.
type timeoutWriter struct {
	http.ResponseWriter

	mu       sync.Mutex
	timedOut bool
	started  bool // the response has begun and can no longer be replaced
}

func (tw *timeoutWriter) WriteHeader(code int) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.timedOut {
		return
	}
	tw.started = true
	tw.ResponseWriter.WriteHeader(code)
}

func (tw *timeoutWriter) Write(p []byte) (int, error) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.timedOut {
		return 0, http.ErrHandlerTimeout
	}
	tw.started = true
	return tw.ResponseWriter.Write(p)
}

// Flush keeps chunked responses such as /stream working: the writes are not
// buffered, so this is the client's own Flush.
func (tw *timeoutWriter) Flush() {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.timedOut {
		return
	}
	if f, ok := tw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// timeout answers 503 while the handler has not written anything yet.
func (tw *timeoutWriter) timeout() {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	tw.timedOut = true
	if tw.started {
		return
	}
	tw.started = true
	header := tw.ResponseWriter.Header()
	header.Set("Content-Type", "text/plain; charset=utf-8")
	header.Set("Connection", "close")
	tw.ResponseWriter.WriteHeader(http.StatusServiceUnavailable)
	_, _ = io.WriteString(tw.ResponseWriter, "timeout\n")
}

type jsonRequest struct {
	Method        string `json:"method"`
	URI           string `json:"uri"`
	Proto         string `json:"proto"`
	ContentLength int64  `json:"content-length"`
	RemoteAddr    string `json:"remote-addr"`
	Close         bool   `json:"close"`
}

type jsonGenerated struct {
	UUID string `json:"uuid"`
	Time string `json:"time"`
}

type jsonResponse struct {
	Request   jsonRequest          `json:"request"`
	Headers   map[string][]string  `json:"headers"`
	Generated jsonGenerated        `json:"generated"`
	Body      string               `json:"body,omitempty"`
}

func innerHandler(w http.ResponseWriter, r *http.Request, requestId string) int {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	buf, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			log.Warn().Int64("limit", maxBytesErr.Limit).Str("requestId", requestId).Msg("Request body too large")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return http.StatusRequestEntityTooLarge
		}
		log.Error().Err(err).Str("requestId", requestId).Msg("Failed to read request body")
		w.WriteHeader(http.StatusBadRequest)
		return http.StatusBadRequest
	}

	sSleep, ok := r.URL.Query()["sleep"]
	if ok {
		time.Sleep(sleepTime(sSleep[0]))
	}

	statusCode := http.StatusOK
	statusParam, ok := r.URL.Query()["status"]
	if ok {
		statusCode = parseStatusCode(statusParam[0])
	}
	if envCode := os.Getenv("HTTP_STATUS_CODE"); envCode != "" {
		if code, err := strconv.Atoi(envCode); err == nil {
			statusCode = code
		}
	}

	cores := 0
	sCores, ok := r.URL.Query()["cores"]
	if ok {
		if n, err := strconv.Atoi(sCores[0]); err == nil {
			cores = n
		}
	}

	stressParam, ok := r.URL.Query()["stress"]
	if ok {
		stress(sleepTime(stressParam[0]), cores)
	}

	newSessID, err := uuid.NewRandom()
	if err != nil {
		log.Warn().Err(err).Str("requestId", requestId).Msg("Failed to generate session ID")
	}

	sessionCookie := &http.Cookie{
		Name:     sessionCookieName,
		Value:    newSessID.String(),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}

	if sessID, err := r.Cookie(sessionCookieName); err == nil {
		sessionCookie.Value = sessID.Value
	}

	http.SetCookie(w, sessionCookie)

	if strings.HasPrefix(r.RequestURI, "/hostname") {
		hostname, err := os.Hostname()
		if err != nil {
			w.WriteHeader(500)
			_, _ = fmt.Fprintf(w, "%s\n", err)
			return 500
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(statusCode)
		_, _ = fmt.Fprintf(w, "Hostname: %s\n", hostname)
		return statusCode
	} else if strings.HasPrefix(r.RequestURI, "/env") {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		for _, e := range os.Environ() {
			pair := strings.SplitN(e, "=", 2)
			if isSensitiveEnvKey(pair[0]) {
				prefix := pair[1]
				if len(prefix) > 3 {
					prefix = prefix[:3]
				}
				_, _ = fmt.Fprintf(w, "%s: %s*****\n", pair[0], prefix)
			} else {
				_, _ = fmt.Fprintf(w, "%s: %s\n", pair[0], pair[1])
			}
		}
		return statusCode
	} else if strings.HasPrefix(r.RequestURI, "/stream") {
		intervalSec := 1
		if sInterval, ok := r.URL.Query()["interval"]; ok {
			if n, err := strconv.Atoi(sInterval[0]); err == nil {
				intervalSec = n
			}
		}

		count := 5
		if sCount, ok := r.URL.Query()["count"]; ok {
			if n, err := strconv.Atoi(sCount[0]); err == nil {
				count = n
			}
		}

		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(statusCode)
		flusher, canFlush := w.(http.Flusher)
		if !canFlush {
			log.Warn().Str("requestId", requestId).Msg("ResponseWriter does not support flushing")
		}

		writeRequestInfo(w, r)
		_, _ = fmt.Fprintf(w, "\n[Received Headers]\n")
		writeHeaders(w, r.Header)

		if canFlush {
			flusher.Flush()
		}

		for i := 0; i < count; i++ {
			time.Sleep(time.Duration(intervalSec) * time.Second)
			_, _ = fmt.Fprintf(w, "%s chunk #%d\n", time.Now().Format("2006-01-02T15:04:05Z07:00"), i)
			if canFlush {
				flusher.Flush()
			}
		}
		return statusCode
	}

	if strings.HasSuffix(r.URL.Path, ".json") {
		u, err := uuid.NewRandom()
		if err != nil {
			log.Warn().Err(err).Str("requestId", requestId).Msg("Failed to generate UUID")
		}

		resp := jsonResponse{
			Request: jsonRequest{
				Method:        r.Method,
				URI:           r.RequestURI,
				Proto:         r.Proto,
				ContentLength: r.ContentLength,
				RemoteAddr:    r.RemoteAddr,
				Close:         r.Close,
			},
			Headers: map[string][]string(r.Header),
			Generated: jsonGenerated{
				UUID: u.String(),
				Time: time.Now().String(),
			},
		}

		_, hasEcho := r.URL.Query()["echo"]
		if hasEcho {
			if r.Method == http.MethodPost {
				resp.Body = string(buf)
			}
		} else if debug {
			if r.Method == http.MethodPost {
				fmt.Printf("----- BEGIN BODY -----\n")
				fmt.Printf("%s", buf)
				fmt.Printf("\n----- END BODY -----\n")
			}
		}

		s, err := json.Marshal(resp)
		if err != nil {
			log.Error().Err(err).Str("requestId", requestId).Msg("Failed to marshal JSON response")
			w.WriteHeader(http.StatusInternalServerError)
			return http.StatusInternalServerError
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		_, _ = fmt.Fprint(w, string(s))
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(statusCode)

		writeRequestInfo(w, r)
		_, _ = fmt.Fprintf(w, "\n[Received Headers]\n")
		writeHeaders(w, r.Header)

		u, err := uuid.NewRandom()
		if err != nil {
			log.Warn().Err(err).Str("requestId", requestId).Msg("Failed to generate UUID")
		}
		_, _ = fmt.Fprintf(w, "\n[Server Generated]\n")
		_, _ = fmt.Fprintf(w, "uuid: %s\n", u.String())
		_, _ = fmt.Fprintf(w, "time: %s\n", time.Now().String())

		_, hasEcho := r.URL.Query()["echo"]
		if hasEcho {
			_, _ = fmt.Fprintf(w, "\n[Received Body]\n")
			if r.Method == http.MethodPost {
				_, _ = fmt.Fprintf(w, "%s", buf)
			}
		} else if debug {
			if r.Method == http.MethodPost {
				fmt.Printf("----- BEGIN HEADERS -----\n")
				for _, k := range sortedHeaderKeys(r.Header) {
					fmt.Printf("%s: %s\n", k, strings.Join(r.Header[k], ", "))
				}
				fmt.Printf("----- END HEADERS -----\n")
				fmt.Printf("----- BEGIN BODY -----\n")
				fmt.Printf("%s", buf)
				fmt.Printf("\n----- END BODY -----\n")
			}
		}
	}

	return statusCode
}

func debugEnv() bool {
	return os.Getenv("DEBUG") != ""
}

func main() {
	zerolog.TimeFieldFormat = time.RFC3339Nano
	zerolog.LevelFieldName = "severity"
	zerolog.SetGlobalLevel(zerolog.InfoLevel)

	var versionFlag bool

	flag.BoolVar(&versionFlag, "version", false, "show version and exit")
	flag.BoolVar(&debug, "debug", debugEnv(), "set log level to DEBUG")

	flag.Parse()

	if versionFlag {
		fmt.Printf("version: %s (commit: %s, date, %s)\n", version, commit, date)
		os.Exit(1)
	}

	if debug {
		zerolog.SetGlobalLevel(zerolog.DebugLevel)
	}

	if s := os.Getenv("MAX_BODY_SIZE"); s != "" {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			maxBodySize = n
		} else {
			log.Warn().Str("value", s).Msg("Invalid MAX_BODY_SIZE, using default")
		}
	}
	log.Info().Int64("maxBodySize", maxBodySize).Msg("Request body size limit")

	listenPort := getEnv("PORT", "8080")
	listenAddr := getEnv("LISTEN_ADDR", "0.0.0.0")

	server := &http.Server{
		Addr:              fmt.Sprintf("%s:%s", listenAddr, listenPort),
		Handler:           timeoutHandler(http.HandlerFunc(handler), handlerTimeout),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       3660 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      writeTimeout,
		MaxHeaderBytes:    1 << 20,
	}

	idleConnsClosed := make(chan struct{})

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh

		log.Info().Msg("Starting server shutdown")

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			log.Error().Err(err).Msg("HTTP server Shutdown error")
		}
		close(idleConnsClosed)
	}()

	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		log.Error().Err(err).Msg("HTTP server ListenAndServe error")
	}

	<-idleConnsClosed
}
