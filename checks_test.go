package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/option"
)

// fakeSheets serves the token endpoint and the Sheets API calls doctor makes.
type fakeSheets struct {
	tabs        map[string][][]any
	writeStatus int // status of the write probe
	scopes      *[]string
}

func (f fakeSheets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	fail := func(code int) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code}})
	}
	switch {
	case r.URL.Path == "/token":
		if f.scopes != nil {
			// The requested scope is a claim of the signed JWT.
			_, claims, _ := strings.Cut(r.FormValue("assertion"), ".")
			claims, _, _ = strings.Cut(claims, ".")
			raw, _ := base64.RawURLEncoding.DecodeString(claims)
			var c struct{ Scope string }
			json.Unmarshal(raw, &c)
			*f.scopes = append(*f.scopes, c.Scope)
		}
		json.NewEncoder(w).Encode(map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 3600})
	case strings.HasSuffix(r.URL.Path, ":batchUpdate"):
		if f.writeStatus != http.StatusOK {
			fail(f.writeStatus)
			return
		}
		w.Write([]byte("{}"))
	case strings.Contains(r.URL.Path, "/values/"):
		_, name, _ := strings.Cut(r.URL.Path, "/values/")
		rows, ok := f.tabs[strings.Trim(name, "'")]
		if !ok {
			fail(http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"values": rows})
	default:
		json.NewEncoder(w).Encode(map[string]any{
			"sheets": []any{map[string]any{"properties": map[string]any{"title": "main"}}},
		})
	}
}

func fakeConfig(t *testing.T, f fakeSheets) appConfig {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	sa, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "bot@example.test",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":    srv.URL + "/token",
	})
	if err != nil {
		t.Fatal(err)
	}
	return appConfig{
		spreadsheetID:  "id",
		credentialsB64: base64.StdEncoding.EncodeToString(sa),
		apiOptions:     []option.ClientOption{option.WithEndpoint(srv.URL)},
	}
}

func TestRunChecks(t *testing.T) {
	header := []any{"testId", "disabledUntil"}
	good := [][]any{header, {"a", "2026-01-01"}, {"b"}}
	tests := []struct {
		name   string
		rows   [][]any
		refs   []string
		write  int
		label  string // the check under test
		status status
		exit   int
	}{
		{"healthy", good, nil, 200, "Write permission", statusOK, 0},
		{"missing column", [][]any{{"testId"}}, nil, 200, "Schema valid", statusError, 1},
		{"empty sheet", [][]any{}, nil, 200, "Schema valid", statusError, 1},
		{"bad date", [][]any{header, {"a", "01/02/2026"}}, nil, 200, "Date formats", statusWarn, 1},
		{"viewer role", good, nil, 403, "Write permission", statusWarn, 1},
		{"reference sheet found", good, []string{"shared"}, 200, `Reference sheet "shared"`, statusOK, 0},
		{"reference sheet missing", good, []string{"nope"}, 200, `Reference sheet "nope"`, statusError, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := fakeConfig(t, fakeSheets{
				tabs:        map[string][][]any{"main": tt.rows, "shared": good},
				writeStatus: tt.write,
			})
			cfg.referenceSheets = tt.refs
			cfg.checkWrite = true
			results := runChecks(context.Background(), cfg, nil)
			if got := exitCode(results); got != tt.exit {
				t.Errorf("exit code %d, want %d (%+v)", got, tt.exit, results)
			}
			for _, r := range results {
				if r.label == tt.label {
					if r.status != tt.status {
						t.Errorf("got %+v, want status %v", r, tt.status)
					}
					return
				}
			}
			t.Fatalf("check %q not run: %+v", tt.label, results)
		})
	}
}

func TestScopeFollowsWriteCheck(t *testing.T) {
	for _, tt := range []struct {
		checkWrite bool
		scope      string
		write      status
	}{
		{false, sheetsReadOnlyScope, statusSkip},
		{true, sheetsScope, statusOK},
	} {
		var scopes []string
		cfg := fakeConfig(t, fakeSheets{
			tabs:        map[string][][]any{"main": {{"testId", "disabledUntil"}}},
			writeStatus: http.StatusOK,
			scopes:      &scopes,
		})
		cfg.checkWrite = tt.checkWrite
		results := runChecks(context.Background(), cfg, nil)
		last := results[len(results)-1]
		if last.label != "Write permission" || last.status != tt.write || exitCode(results) != 0 {
			t.Errorf("checkWrite=%v: %+v", tt.checkWrite, results)
		}
		if len(scopes) == 0 || scopes[0] != tt.scope {
			t.Errorf("checkWrite=%v requested %v", tt.checkWrite, scopes)
		}
	}
}

func TestCredentialsFileFromEnv(t *testing.T) {
	for _, tt := range []struct{ skipper, google, want string }{
		{"a", "", "a"}, {"", "b", "b"}, {"a", "b", "a"}, {"", "", ""},
	} {
		t.Setenv("SKIPPER_CREDENTIALS_FILE", tt.skipper)
		t.Setenv("GOOGLE_CREDENTIALS_FILE", tt.google)
		if got := credentialsFileFromEnv(); got != tt.want {
			t.Errorf("%+v: got %q", tt, got)
		}
	}
}

func TestPolicyChecks(t *testing.T) {
	day := func(n int) string { return time.Now().UTC().AddDate(0, 0, n).Format(time.DateOnly) }
	rows := [][]any{
		{"testId", "disabledUntil"},
		{"A  Test", day(-8)},
		{"b", day(-7)},
		{"c", day(30)},
		{"gone", day(31)},
		{"", "soon"},
	}
	list := filepath.Join(t.TempDir(), "ids.txt")
	if err := os.WriteFile(list, []byte("a test\r\nB\n\nc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	known, err := readTestIDs(list)
	if err != nil {
		t.Fatal(err)
	}
	cfg := fakeConfig(t, fakeSheets{tabs: map[string][][]any{"main": rows}})
	cfg.maxExpiredDays, cfg.maxDisabledDays, cfg.knownIDs = 7, 30, known

	got := map[string]string{}
	for _, r := range runChecks(context.Background(), cfg, nil) {
		got[r.label] = r.detail
	}
	for label, want := range map[string]string{
		"Stale dates":       "1 expired more than 7 days ago (rows 2)",
		"Quarantine length": "1 disabled more than 30 days ahead (rows 5)",
		"Orphans":           "1 not in the test list (rows 5)",
	} {
		if got[label] != want {
			t.Errorf("%s: got %q, want %q", label, got[label], want)
		}
	}

	if err := os.WriteFile(list, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readTestIDs(list); err == nil {
		t.Error("an empty list must be an error")
	}
}
