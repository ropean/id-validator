package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	idvalidator "github.com/guanguans/id-validator"
)

//go:embed web
var webFiles embed.FS

type response struct {
	Success bool        `json:"success"`
	Data    interface{} `json:"data,omitempty"`
	Error   string      `json:"error,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// The ID number travels in the body, never in the address: proxies, CDNs and
// browsers keep addresses in logs and histories.
type query struct {
	ID     string `json:"id"`
	Strict bool   `json:"strict"`
}

type server struct {
	config  config
	limiter *rateLimiter
}

// api answers one method, within the rate limit.
func (s *server) api(method string, handle func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			w.Header().Set("Allow", method)
			writeJSON(w, http.StatusMethodNotAllowed, response{Error: "use " + method})
			return
		}
		if wait := s.limiter.allow(s.config.trusted.clientIP(r)); wait > 0 {
			w.Header().Set("Retry-After", fmt.Sprint(wait))
			writeJSON(w, http.StatusTooManyRequests, response{Error: "请求过于频繁，请稍后再试"})
			return
		}
		handle(w, r)
	}
}

func (s *server) withQuery(handle func(http.ResponseWriter, query)) http.HandlerFunc {
	return s.api(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		var q query
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.config.maxBodyBytes)).Decode(&q)
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			writeJSON(w, http.StatusRequestEntityTooLarge, response{Error: "request body too large"})
		case err != nil:
			writeJSON(w, http.StatusBadRequest, response{Error: `send JSON: {"id":"...","strict":true}`})
		default:
			handle(w, q)
		}
	})
}

func handleValidate(w http.ResponseWriter, q query) {
	writeJSON(w, http.StatusOK, response{Success: true, Data: idvalidator.IsValid(q.ID, q.Strict)})
}

func handleInfo(w http.ResponseWriter, q query) {
	info, err := idvalidator.GetInfo(q.ID, q.Strict)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, response{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, response{Success: true, Data: info})
}

func handleUpgrade(w http.ResponseWriter, q query) {
	result, err := idvalidator.UpgradeId(q.ID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, response{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, response{Success: true, Data: result})
}

func handleFake(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, response{Success: true, Data: idvalidator.FakeId()})
}

func handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func newHandler(c config, static http.Handler) http.Handler {
	s := &server{config: c, limiter: newRateLimiter(c.ratePerMinute)}
	mux := http.NewServeMux()
	mux.HandleFunc("/validate", s.withQuery(handleValidate))
	mux.HandleFunc("/info", s.withQuery(handleInfo))
	mux.HandleFunc("/upgrade", s.withQuery(handleUpgrade))
	mux.HandleFunc("/fake", s.api(http.MethodGet, handleFake))
	mux.HandleFunc("/healthz", handleHealth)
	mux.Handle("/", static)
	h := securityHeaders(mux)
	if c.logRequests {
		h = accessLog(c.trusted, h)
	}
	return h
}

func staticFiles() (http.Handler, error) {
	// `make dev`: the page from disk, so an edit shows without a build.
	if os.Getenv("CONFIG_FILE") == "" && os.Getenv("DEV") == "1" {
		return http.FileServer(http.Dir("cmd/server/web")), nil
	}
	sub, err := fs.Sub(webFiles, "web")
	return http.FileServer(http.FS(sub)), err
}

// healthcheck is the image's HEALTHCHECK: it has no shell, curl or wget.
func healthcheck() error {
	client := http.Client{Timeout: 4 * time.Second}
	res, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New(res.Status)
	}
	return nil
}

func serve(c config) error {
	static, err := staticFiles()
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           newHandler(c, static),
		ReadHeaderTimeout: min(10*time.Second, c.requestTimeout),
		ReadTimeout:       c.requestTimeout,
		WriteTimeout:      c.requestTimeout,
		IdleTimeout:       c.keepAliveTimeout,
	}
	stop, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	fmt.Println("Server listening on http://localhost:" + port)
	select {
	case err := <-failed:
		return err
	case <-stop.Done():
	}
	// Finish the open requests; stop_grace_period in the compose file is longer.
	fmt.Println("Shutting down")
	ctx, done := context.WithTimeout(context.Background(), c.requestTimeout+5*time.Second)
	defer done()
	return srv.Shutdown(ctx)
}

func run(args []string) error {
	if len(args) > 0 && args[0] == "healthcheck" {
		return healthcheck()
	}
	c, err := loadConfig()
	if err != nil {
		return err
	}
	if len(args) > 0 {
		if args[0] != "check-config" {
			return errors.New("usage: server [check-config | healthcheck]")
		}
		fmt.Println("config ok")
		return nil
	}
	return serve(c)
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		os.Exit(1)
	}
}
