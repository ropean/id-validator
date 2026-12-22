package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The port inside the container: a constant, never a setting. Only the host
// side of the mapping changes (APP_PORT in deploy/docker/.env).
const port = "5100"

type config struct {
	maxBodyBytes     int64
	requestTimeout   time.Duration
	keepAliveTimeout time.Duration
	ratePerMinute    int
	trusted          trustedProxies
	logRequests      bool
}

// Every setting with its default, as in deploy/docker/app.env.example.
var defaults = map[string]string{
	"REQUEST_MAX_BODY_BYTES":     "65536",
	"REQUEST_TIMEOUT_SECONDS":    "60",
	"KEEP_ALIVE_TIMEOUT_SECONDS": "75",
	"RATE_LIMIT_PER_MINUTE":      "120",
	"TRUSTED_PROXIES":            "",
	"LOG_LEVEL":                  "info",
}

// loadConfig reads the file CONFIG_FILE names (the image sets it), at every
// start, so a restart applies an edit. Without it, in local development, the
// settings come from the environment. Errors name a setting or a line, never
// a value: they go to the log.
func loadConfig() (config, error) {
	file := os.Getenv("CONFIG_FILE")
	values := map[string]string{}
	var problems []string
	if file == "" {
		for name := range defaults {
			values[name] = os.Getenv(name)
		}
	} else {
		text, err := os.ReadFile(file)
		if err != nil {
			var pathErr *fs.PathError
			if errors.As(err, &pathErr) {
				err = pathErr.Err
			}
			return config{}, fmt.Errorf("cannot read %s as uid %d (%w): make app.env from app.env.example", file, os.Getuid(), err)
		}
		values, problems = parseEnv(string(text))
		for name := range defaults {
			if os.Getenv(name) != "" {
				problems = append(problems, name+": set in the environment too, keep it in the file only")
			}
		}
	}

	get := func(name string) string {
		if v := values[name]; v != "" {
			return v
		}
		return defaults[name]
	}
	number := func(name string, min, max int) int {
		n, err := strconv.Atoi(get(name))
		if err != nil || n < min || n > max {
			problems = append(problems, fmt.Sprintf("%s: a whole number from %d to %d", name, min, max))
		}
		return n
	}
	c := config{
		maxBodyBytes:     int64(number("REQUEST_MAX_BODY_BYTES", 1024, 8<<20)),
		requestTimeout:   time.Duration(number("REQUEST_TIMEOUT_SECONDS", 1, 3600)) * time.Second,
		keepAliveTimeout: time.Duration(number("KEEP_ALIVE_TIMEOUT_SECONDS", 1, 3600)) * time.Second,
		ratePerMinute:    number("RATE_LIMIT_PER_MINUTE", 1, 1_000_000),
	}
	var err error
	if c.trusted, err = parseTrusted(get("TRUSTED_PROXIES")); err != nil {
		problems = append(problems, "TRUSTED_PROXIES: "+err.Error())
	}
	switch get("LOG_LEVEL") {
	case "info":
		c.logRequests = true
	case "warn":
	default:
		problems = append(problems, "LOG_LEVEL: info or warn")
	}
	if len(problems) > 0 {
		return config{}, errors.New("invalid configuration:\n  " + strings.Join(problems, "\n  "))
	}
	return c, nil
}

var envLine = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)=(.*)$`)

func parseEnv(text string) (map[string]string, []string) {
	values := map[string]string{}
	var problems []string
	for i, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		m := envLine.FindStringSubmatch(strings.TrimSuffix(line, "\r"))
		if m == nil {
			problems = append(problems, fmt.Sprintf("line %d: not NAME=value", i+1))
			continue
		}
		name := m[1]
		if _, known := defaults[name]; !known {
			problems = append(problems, name+": not a setting of this application")
		} else if _, twice := values[name]; twice {
			problems = append(problems, fmt.Sprintf("line %d: %s is set twice", i+1, name))
		} else {
			values[name] = envValue(m[2])
		}
	}
	return values, problems
}

var escapes = map[byte]byte{'n': '\n', 'r': '\r', 't': '\t'}

// envValue undoes the quoting of the env file: escapes in double quotes,
// everything literal in single quotes, else trimmed up to a ` #` comment.
// `$` is an ordinary character.
func envValue(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, `"`) {
		var out strings.Builder
		for i := 1; i < len(s) && s[i] != '"'; i++ {
			c := s[i]
			if c == '\\' && i+1 < len(s) {
				i++
				c = s[i]
				if e, ok := escapes[c]; ok {
					c = e
				}
			}
			out.WriteByte(c)
		}
		return out.String()
	}
	if strings.HasPrefix(s, "'") {
		inner, _, _ := strings.Cut(s[1:], "'")
		return inner
	}
	for i := 1; i < len(s); i++ {
		if s[i] == '#' && (s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimSpace(s[:i])
		}
	}
	if strings.HasPrefix(s, "#") {
		return ""
	}
	return s
}

func parseTrusted(list string) (trustedProxies, error) {
	var t trustedProxies
	for _, item := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' }) {
		if item == "cloudflare" {
			t.cloudflare = true
			continue
		}
		prefix, err := netip.ParsePrefix(item)
		if err != nil {
			return t, errors.New("`cloudflare` or address ranges such as 203.0.113.0/24, comma separated")
		}
		t.ranges = append(t.ranges, prefix.Masked())
	}
	return t, nil
}
