// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// Redacted replaces every credential value the API would otherwise return.
const Redacted = "[redacted]"

var (
	uriUserinfoRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^:/@\s]*):([^@\s]*)@`)
	dsnPasswordRe = regexp.MustCompile(`(?i)(\bpassword\s*=\s*)('[^']*'|[^\s]+)`)
)

func isCredentialKey(k string) bool {
	k = strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(k, "_", ""), "-", ""))
	switch k {
	case "password", "pass", "passwd", "pwd", "secret", "token", "apikey", "privatekey", "clientsecret", "signingkey", "accesskey", "secretkey", "sessiontoken":
		return true
	}
	return strings.HasSuffix(k, "password") || strings.HasSuffix(k, "secret") || strings.HasSuffix(k, "token")
}

// RedactString strips the password from URIs (scheme://user:pass@host) and
// key=value DSNs, keeping the user name visible.
func RedactString(s string) string {
	s = uriUserinfoRe.ReplaceAllString(s, "$1:"+Redacted+"@")
	return dsnPasswordRe.ReplaceAllString(s, "$1"+Redacted)
}

// RedactValue walks a decoded JSON value and redacts credentials in place.
func RedactValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if s, ok := val.(string); ok && s != "" && isCredentialKey(k) {
				t[k] = Redacted
				continue
			}
			t[k] = RedactValue(val)
		}
		return t
	case []any:
		for i := range t {
			t[i] = RedactValue(t[i])
		}
		return t
	case string:
		return RedactString(t)
	}
	return v
}

// RedactConnection returns a copy of a tenant connection map without
// credentials. password_set tells the caller one was registered.
func RedactConnection(c map[string]string) map[string]string {
	out := make(map[string]string, len(c)+1)
	for k, v := range c {
		switch {
		case v != "" && isCredentialKey(k):
			out[k] = Redacted
			out[k+"_set"] = "true"
		default:
			out[k] = RedactString(v)
		}
	}
	return out
}

type redactWriter struct {
	http.ResponseWriter
	buf     bytes.Buffer
	status  int
	capture bool
	decided bool
}

func (w *redactWriter) decide() {
	if w.decided {
		return
	}
	w.decided = true
	w.capture = strings.Contains(strings.ToLower(w.Header().Get("Content-Type")), "json")
	if !w.capture {
		if w.status == 0 {
			w.status = http.StatusOK
		}
		w.ResponseWriter.WriteHeader(w.status)
	}
}

func (w *redactWriter) WriteHeader(code int) {
	w.status = code
	w.decide()
}

func (w *redactWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.decide()
	if w.capture {
		return w.buf.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

func (w *redactWriter) flush() {
	if !w.decided || !w.capture {
		return
	}
	body := w.buf.Bytes()
	var v any
	if err := json.Unmarshal(body, &v); err == nil {
		if out, err := json.Marshal(RedactValue(v)); err == nil {
			body = append(out, '\n')
		}
	} else {
		body = []byte(RedactString(string(body)))
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.ResponseWriter.WriteHeader(w.status)
	_, _ = w.ResponseWriter.Write(body)
}

// RedactSecrets is the last line of defence for every JSON response: any
// credential-named field and any password inside a URI or DSN is replaced
// with Redacted, whichever handler produced it.
func RedactSecrets(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &redactWriter{ResponseWriter: w}
		next.ServeHTTP(rw, r)
		rw.flush()
	})
}
