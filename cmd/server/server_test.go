package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const validID = "500154199301135886" // the README's example

func load(t *testing.T, text string) (config, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "app.env")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", file)
	return loadConfig()
}

func handler(t *testing.T, text string) http.Handler {
	t.Helper()
	c, err := load(t, text)
	if err != nil {
		t.Fatal(err)
	}
	static, err := staticFiles()
	if err != nil {
		t.Fatal(err)
	}
	return newHandler(c, static)
}

func call(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, target, strings.NewReader(body)))
	return w
}

func TestAPI(t *testing.T) {
	h := handler(t, "LOG_LEVEL=warn\n")
	for _, c := range []struct {
		method, path, body string
		status             int
		want               string
	}{
		{"POST", "/validate", `{"id":"` + validID + `"}`, 200, `"data":true`},
		// Strict: its address code was not in use yet in the year of birth.
		{"POST", "/validate", `{"id":"` + validID + `","strict":true}`, 200, `"data":false`},
		{"POST", "/validate", `{"id":"1"}`, 200, `"data":false`},
		{"POST", "/info", `{"id":"` + validID + `"}`, 200, `"AddressCode":500154`},
		{"POST", "/info", `{"id":"1"}`, 400, `"success":false`},
		{"POST", "/upgrade", `{"id":"610104620927690"}`, 200, `"data":"610104196209276908"`},
		{"POST", "/validate", "id=1", 400, "send JSON"},
		{"POST", "/validate", `{"id":"` + strings.Repeat("1", 70000) + `"}`, 413, "too large"},
		{"GET", "/validate?id=" + validID, "", 405, "use POST"},
		{"GET", "/fake", "", 200, `"success":true`},
		{"GET", "/healthz", "", 200, `{"ok":true}`},
		{"GET", "/", "", 200, "<html"},
	} {
		w := call(h, c.method, c.path, c.body)
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s %s: %d %.120s", c.method, c.path, w.Code, w.Body)
		}
		for _, name := range []string{"X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy", "Content-Security-Policy"} {
			if w.Header().Get(name) == "" {
				t.Errorf("%s %s: no %s", c.method, c.path, name)
			}
		}
	}
}

func TestPageSendsNoIDInAnAddress(t *testing.T) {
	page, err := webFiles.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(page), "?id=") {
		t.Error("the page puts an ID number in an address")
	}
}

func TestAccessLogHasNoID(t *testing.T) {
	h := handler(t, "")
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = write
	call(h, "GET", "/validate?id="+validID, "")
	call(h, "POST", "/validate", `{"id":"`+validID+`"}`)
	call(h, "GET", "/healthz", "")
	os.Stdout = stdout
	write.Close()
	buf := make([]byte, 4096)
	n, _ := read.Read(buf)
	log := string(buf[:n])
	if strings.Contains(log, validID) || strings.Count(log, `"/validate"`) != 2 || strings.Contains(log, "healthz") {
		t.Errorf("log: %q", log)
	}
}

func TestRateLimit(t *testing.T) {
	h := handler(t, "RATE_LIMIT_PER_MINUTE=2\nLOG_LEVEL=warn\n")
	for i, want := range []int{200, 200, 429} {
		if w := call(h, "GET", "/fake", ""); w.Code != want {
			t.Errorf("request %d: %d", i+1, w.Code)
		}
	}
	if w := call(h, "GET", "/healthz", ""); w.Code != 200 {
		t.Error("the health check is limited")
	}
	now := time.Now()
	l := newRateLimiter(1)
	l.now = func() time.Time { return now }
	a, b := netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("2001:db8::2")
	if l.allow(a) != 0 || l.allow(b) == 0 {
		t.Error("one IPv6 /64 is one client")
	}
	now = now.Add(time.Minute)
	if l.allow(a) != 0 {
		t.Error("a new minute starts over")
	}
}

func TestClientIP(t *testing.T) {
	cf, err := parseTrusted("cloudflare, 203.0.113.0/24")
	if err != nil {
		t.Fatal(err)
	}
	const edge = "173.245.48.5"
	for _, c := range []struct {
		name            string
		trust           trustedProxies
		peer, xff, cfIP string
		want            string
	}{
		{"direct, forged headers", cf, "198.51.100.7:1", "1.1.1.1", "2.2.2.2", "198.51.100.7"},
		{"host proxy", trustedProxies{}, "172.18.0.1:1", "198.51.100.7", "", "198.51.100.7"},
		{"cloudflare declared", cf, "172.18.0.1:1", "198.51.100.7, " + edge, "198.51.100.9", "198.51.100.9"},
		{"cloudflare not declared", trustedProxies{}, "172.18.0.1:1", "198.51.100.7, " + edge, "2.2.2.2", edge},
		{"around cloudflare", cf, "172.18.0.1:1", "1.1.1.1, 198.51.100.7", "2.2.2.2", "198.51.100.7"},
		{"declared range", cf, "172.18.0.1:1", "198.51.100.7, 203.0.113.4", "", "198.51.100.7"},
		{"nonsense", cf, "172.18.0.1:1", "x", "", "172.18.0.1"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.peer
		r.Header.Set("X-Forwarded-For", c.xff)
		if c.cfIP != "" {
			r.Header.Set("CF-Connecting-IP", c.cfIP)
		}
		if got := c.trust.clientIP(r).String(); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestConfig(t *testing.T) {
	c, err := load(t, "# note\n\nRATE_LIMIT_PER_MINUTE=\"5\"\r\nTRUSTED_PROXIES=cloudflare # why\nLOG_LEVEL='warn'\n")
	if err != nil || c.ratePerMinute != 5 || !c.trusted.cloudflare || c.logRequests || c.requestTimeout != time.Minute {
		t.Errorf("%+v %v", c, err)
	}
	t.Setenv("LOG_LEVEL", "info")
	_, err = load(t, "RATE_LIMT=hush\nPORT=1\nhush\nRATE_LIMIT_PER_MINUTE=hush\nTRUSTED_PROXIES=hush\nTRUSTED_PROXIES=a\n")
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"RATE_LIMT: not a setting", "PORT: not a setting", "line 3: not NAME", "RATE_LIMIT_PER_MINUTE: a whole", "TRUSTED_PROXIES: `cl", "set twice", "LOG_LEVEL: set in the env"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "hush") {
		t.Error("a value is in the error")
	}
	t.Setenv("CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	if _, err = loadConfig(); err == nil || !strings.Contains(err.Error(), "app.env.example") {
		t.Error(err)
	}
}

func TestExampleHoldsEverySetting(t *testing.T) {
	text, err := os.ReadFile("../../deploy/docker/app.env.example")
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range defaults {
		if !strings.Contains(string(text), "\n# "+name+"="+value+"\n") {
			t.Errorf("%s with its default is not in the example", name)
		}
	}
}

func TestEnvValue(t *testing.T) {
	for raw, want := range map[string]string{
		`pa$word`: `pa$word`, `"a \"b\" \\ \$c #d" # x`: `a "b" \ $c #d`, `'a\n#'`: `a\n#`, `ab#c #d`: `ab#c`, ``: ``,
	} {
		if got := envValue(raw); got != want {
			t.Errorf("%s: %q", raw, got)
		}
	}
}
