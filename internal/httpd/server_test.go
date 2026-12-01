package httpd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ziggybadans/control-panel/internal/apps"
	"github.com/ziggybadans/control-panel/internal/audit"
	"github.com/ziggybadans/control-panel/internal/auth"
	"github.com/ziggybadans/control-panel/internal/config"
	"github.com/ziggybadans/control-panel/internal/events"
	"github.com/ziggybadans/control-panel/internal/fans"
	"github.com/ziggybadans/control-panel/internal/files"
	"github.com/ziggybadans/control-panel/internal/jobs"
	"github.com/ziggybadans/control-panel/internal/mc"
	"github.com/ziggybadans/control-panel/internal/metrics"
	"github.com/ziggybadans/control-panel/internal/plex"
	"github.com/ziggybadans/control-panel/internal/prefs"
	"github.com/ziggybadans/control-panel/internal/qbit"
	"github.com/ziggybadans/control-panel/internal/sched"
	"github.com/ziggybadans/control-panel/internal/services"
	"github.com/ziggybadans/control-panel/internal/storage"
	"github.com/ziggybadans/control-panel/internal/term"
)

func testServer(t *testing.T, authMode string) *Server {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Auth.Mode = authMode
	cfg.DataDir = dir
	bus := events.NewBus()
	runner := jobs.NewRunner()
	return New(Deps{
		Cfg:      cfg,
		Version:  "test",
		Bus:      bus,
		Sessions: auth.NewSessions(time.Hour, dir),
		Limiter:  auth.NewLoginLimiter(5, time.Minute),
		Audit:    audit.New(dir),
		Prefs:    prefs.New(dir),
		Jobs:     runner,
		Sampler:  metrics.NewSampler(metrics.NewMockCollector("test"), bus, time.Second, 60),
		Storage:  storage.NewMockProvider(),
		Services: services.NewMockProvider(),
		Plex:     plex.NewMockProvider(),
		Apps:     apps.NewMockProvider(),
		MC:       mc.NewMockService(bus, runner, dir),
		Fans:     fans.NewController(fans.NewMockProvider(), bus, dir, time.Second, true),
		Files: files.New([]config.FilesRoot{
			{Name: "data", Path: dir},
			{Name: "ro", Path: dir, ReadOnly: true},
		}),
		Term:  term.NewManager(term.NewMockLauncher(), 2, time.Minute),
		Sched: sched.NewEngine(dir, permissiveExec{}),
	})
}

// permissiveExec accepts every schedule target (scheduler API tests).
type permissiveExec struct{}

func (permissiveExec) Run(ctx context.Context, s sched.Schedule) (string, error) { return "ok", nil }
func (permissiveExec) ValidateTarget(s sched.Schedule) error                     { return nil }

func TestScheduleValidationOverHTTP(t *testing.T) {
	h := testServer(t, "none").Handler()
	hdr := map[string]string{"X-CP": "1"}

	// An action outside the allowlist is rejected outright.
	rec := doBody(h, "POST", "/api/schedules",
		`{"name":"evil","enabled":true,"every":"6h","action":"shell.exec","command":"rm -rf /"}`, hdr)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("invalid action: got %d, want 422", rec.Code)
	}
	// A valid backup schedule is accepted.
	rec = doBody(h, "POST", "/api/schedules",
		`{"name":"nightly","enabled":true,"daily":"04:00","action":"mc.backup","server":"survival","keep":7,"nextRun":0}`, hdr)
	if rec.Code != http.StatusCreated {
		t.Errorf("valid schedule: got %d body %s", rec.Code, rec.Body.String())
	}
}

func do(h http.Handler, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDangerousEndpointsRequireConfirmHeader(t *testing.T) {
	h := testServer(t, "none").Handler()
	cases := []struct {
		method, path, target string
	}{
		{"POST", "/api/minecraft/survival/stop", "survival"},
		{"POST", "/api/minecraft/survival/kill", "survival"},
		{"POST", "/api/services/smbd.service/stop", "smbd.service"},
		{"POST", "/api/storage/snapraid/sync", "sync"},
		{"DELETE", "/api/minecraft/survival/backups/x.tar.gz", "x.tar.gz"},
		{"PUT", "/api/fans/mock:pwm1", "mock:pwm1"},
		{"POST", "/api/terminal", "terminal"},
	}
	for _, c := range cases {
		// Without X-Confirm: rejected with 428.
		rec := do(h, c.method, c.path, map[string]string{"X-CP": "1"})
		if rec.Code != http.StatusPreconditionRequired {
			t.Errorf("%s %s without confirm: got %d, want 428", c.method, c.path, rec.Code)
		}
		// With the WRONG confirm value: still rejected.
		rec = do(h, c.method, c.path, map[string]string{"X-CP": "1", "X-Confirm": "wrong"})
		if rec.Code != http.StatusPreconditionRequired {
			t.Errorf("%s %s with wrong confirm: got %d, want 428", c.method, c.path, rec.Code)
		}
	}
}

func TestMutationsRequireCSRFHeader(t *testing.T) {
	h := testServer(t, "none").Handler()
	rec := do(h, "POST", "/api/minecraft/survival/start", nil)
	if rec.Code != http.StatusForbidden {
		t.Errorf("mutation without X-CP: got %d, want 403", rec.Code)
	}
	rec = do(h, "POST", "/api/minecraft/creative/start", map[string]string{
		"X-CP": "1", "Origin": "http://evil.example",
	})
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin mutation: got %d, want 403", rec.Code)
	}
}

func TestAuthRequiredWhenPasswordMode(t *testing.T) {
	h := testServer(t, "password").Handler()
	rec := do(h, "GET", "/api/minecraft", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated request: got %d, want 401", rec.Code)
	}
	// Session probe is public so the login screen can render.
	rec = do(h, "GET", "/api/auth/session", nil)
	if rec.Code != http.StatusOK {
		t.Errorf("session probe: got %d, want 200", rec.Code)
	}
}

func TestClientIPTrustedProxies(t *testing.T) {
	s := testServer(t, "none")

	req := httptest.NewRequest("GET", "/api/health", nil)
	req.RemoteAddr = "203.0.113.7:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.9")
	// No trusted proxies configured: XFF is attacker-controlled, ignore it.
	if got := s.clientIP(req); got != "203.0.113.7" {
		t.Errorf("untrusted XFF honored: got %q", got)
	}

	s.Cfg.TrustedProxies = []string{"203.0.113.7"}
	s.trustedProxies = s.Cfg.TrustedProxyNets()
	// Trusted proxy in front: use the rightmost non-trusted hop.
	if got := s.clientIP(req); got != "198.51.100.9" {
		t.Errorf("XFF via trusted proxy: got %q, want 198.51.100.9", got)
	}
	// Spoofed extra hops from the client stay behind the real client hop.
	req.Header.Set("X-Forwarded-For", "10.9.9.9, 198.51.100.9")
	if got := s.clientIP(req); got != "198.51.100.9" {
		t.Errorf("rightmost non-trusted hop: got %q, want 198.51.100.9", got)
	}
}

func TestSecureRequestViaProxy(t *testing.T) {
	s := testServer(t, "password")
	req := httptest.NewRequest("POST", "/api/auth/login", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	req.Header.Set("X-Forwarded-Proto", "https")
	// Not a trusted proxy: the header is anyone's to send.
	if s.secureRequest(req) {
		t.Error("X-Forwarded-Proto honored from an untrusted address")
	}
	s.Cfg.TrustedProxies = []string{"127.0.0.1/32"}
	s.trustedProxies = s.Cfg.TrustedProxyNets()
	if !s.secureRequest(req) {
		t.Error("https via trusted proxy not seen as secure")
	}
	req.Header.Set("X-Forwarded-Proto", "http")
	if s.secureRequest(req) {
		t.Error("plain http via trusted proxy seen as secure")
	}
}

func doBody(h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestFilesSafety(t *testing.T) {
	h := testServer(t, "none").Handler()
	hdr := map[string]string{"X-CP": "1"}

	// Delete without the confirm header: 428.
	rec := doBody(h, "POST", "/api/files/op",
		`{"root":"data","action":"delete","path":"x.txt"}`, hdr)
	if rec.Code != http.StatusPreconditionRequired {
		t.Errorf("delete without confirm: got %d, want 428", rec.Code)
	}

	// Any write on a read-only root: 403, even with confirm.
	rec = doBody(h, "POST", "/api/files/op",
		`{"root":"ro","action":"delete","path":"x.txt"}`,
		map[string]string{"X-CP": "1", "X-Confirm": "x.txt"})
	if rec.Code != http.StatusForbidden {
		t.Errorf("delete on read-only root: got %d, want 403", rec.Code)
	}
	rec = doBody(h, "POST", "/api/files/op",
		`{"root":"ro","action":"mkdir","path":"new"}`, hdr)
	if rec.Code != http.StatusForbidden {
		t.Errorf("mkdir on read-only root: got %d, want 403", rec.Code)
	}
	rec = doBody(h, "POST", "/api/files/upload?root=ro", "", hdr)
	if rec.Code != http.StatusForbidden {
		t.Errorf("upload to read-only root: got %d, want 403", rec.Code)
	}

	// Path traversal is refused.
	rec = doBody(h, "GET", "/api/files/list?root=data&path=..%2F..%2Fetc", "", hdr)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("traversal list: got %d, want 422", rec.Code)
	}

	// Unknown root.
	rec = doBody(h, "GET", "/api/files/list?root=nope", "", hdr)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown root: got %d, want 404", rec.Code)
	}
}

func TestQbitActionSafety(t *testing.T) {
	s := testServer(t, "none")
	s.Qbit = qbit.NewMockProvider()
	h := s.Handler()
	hdr := map[string]string{"X-CP": "1"}
	hash := qbit.MockHashes.Dune

	// Anything outside the action allowlist is refused before it reaches
	// the WebUI.
	rec := doBody(h, "POST", "/api/qbit/setLocation",
		`{"hashes":["`+hash+`"]}`, hdr)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("unlisted action: got %d, want 400", rec.Code)
	}
	// Hashes are validated, so no arbitrary form values reach qBittorrent.
	rec = doBody(h, "POST", "/api/qbit/pause", `{"hashes":["../../etc"]}`, hdr)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("invalid hash: got %d, want 400", rec.Code)
	}
	// Deleting needs the confirmation header naming the torrent.
	rec = doBody(h, "POST", "/api/qbit/delete", `{"hashes":["`+hash+`"]}`, hdr)
	if rec.Code != http.StatusPreconditionRequired {
		t.Errorf("delete without confirm: got %d, want 428", rec.Code)
	}
	rec = doBody(h, "POST", "/api/qbit/delete", `{"hashes":["`+hash+`"]}`,
		map[string]string{"X-CP": "1", "X-Confirm": "wrong"})
	if rec.Code != http.StatusPreconditionRequired {
		t.Errorf("delete with wrong confirm: got %d, want 428", rec.Code)
	}
	// "all" is only ever a pause/resume wildcard, never a delete target.
	rec = doBody(h, "POST", "/api/qbit/delete", `{"hashes":["all"]}`,
		map[string]string{"X-CP": "1", "X-Confirm": "all"})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("delete all: got %d, want 400", rec.Code)
	}
	// Bulk pause is confirm-gated too.
	rec = doBody(h, "POST", "/api/qbit/pause", `{"hashes":["all"]}`, hdr)
	if rec.Code != http.StatusPreconditionRequired {
		t.Errorf("pause all without confirm: got %d, want 428", rec.Code)
	}
	rec = doBody(h, "POST", "/api/qbit/pause", `{"hashes":["`+hash+`"]}`, hdr)
	if rec.Code != http.StatusOK {
		t.Errorf("single pause: got %d %s", rec.Code, rec.Body.String())
	}

	// Read-only deployments refuse every action.
	s.Cfg.QBittorrent.AllowActions = new(bool)
	rec = doBody(s.Handler(), "POST", "/api/qbit/pause", `{"hashes":["`+hash+`"]}`, hdr)
	if rec.Code != http.StatusForbidden {
		t.Errorf("action with allow_actions=false: got %d, want 403", rec.Code)
	}
}

func TestQbitUnconfiguredByDefault(t *testing.T) {
	h := testServer(t, "none").Handler()
	rec := do(h, "GET", "/api/qbit", map[string]string{"X-CP": "1"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"configured":false`) {
		t.Errorf("qbit status: got %d %s", rec.Code, rec.Body.String())
	}
	rec = doBody(h, "POST", "/api/qbit/pause", `{"hashes":["all"]}`, map[string]string{"X-CP": "1"})
	if rec.Code != http.StatusNotImplemented {
		t.Errorf("action while unconfigured: got %d, want 501", rec.Code)
	}
}

// The watchability verdict needs the Radarr/Sonarr join; without a runtime
// there is nothing to compare the ETA against.
func TestQbitMediaJoin(t *testing.T) {
	s := testServer(t, "none")
	s.Qbit = qbit.NewMockProvider()
	st := s.qbitStatus(context.Background())
	var found bool
	for _, tor := range st.Torrents {
		if tor.Hash != qbit.MockHashes.Dune {
			continue
		}
		found = true
		if tor.Media == "" || tor.RuntimeSec == 0 {
			t.Errorf("torrent not matched to its Radarr item: %+v", tor)
		}
		if tor.Watch.Verdict == "unknown" {
			t.Errorf("verdict stayed unknown despite a runtime: %+v", tor.Watch)
		}
	}
	if !found {
		t.Fatal("mock torrent missing from the status")
	}
}

func TestPowerDisabledByDefault(t *testing.T) {
	h := testServer(t, "none").Handler()
	rec := do(h, "POST", "/api/power/reboot", map[string]string{
		"X-CP": "1", "X-Confirm": "reboot",
	})
	if rec.Code != http.StatusForbidden {
		t.Errorf("power action with power.allow=false: got %d, want 403", rec.Code)
	}
}

func TestTerminalDisabledWithoutLauncher(t *testing.T) {
	s := testServer(t, "none")
	s.Term = term.NewManager(nil, 2, time.Minute) // feature not configured
	h := s.Handler()
	rec := do(h, "POST", "/api/terminal", map[string]string{
		"X-CP": "1", "X-Confirm": "terminal",
	})
	if rec.Code != http.StatusForbidden {
		t.Errorf("terminal create while disabled: got %d, want 403", rec.Code)
	}
	rec = do(h, "GET", "/api/terminal", map[string]string{"X-CP": "1"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Errorf("terminal status while disabled: got %d %s", rec.Code, rec.Body.String())
	}
}

// Downloads must resume: a ranged request gets 206 with just that slice, and
// a missing path is a 404 up front rather than an empty 200 zip.
func TestFilesDownloadResume(t *testing.T) {
	s := testServer(t, "none")
	h := s.Handler()
	root, _ := s.Files.Get("data")
	body := strings.Repeat("0123456789", 1000)
	if err := os.WriteFile(filepath.Join(root.Path, "big.bin"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := do(h, "GET", "/api/files/download?root=data&path=big.bin", nil)
	if rec.Code != http.StatusOK || rec.Body.Len() != len(body) {
		t.Fatalf("full download: %d, %d bytes", rec.Code, rec.Body.Len())
	}
	if rec.Header().Get("Accept-Ranges") != "bytes" {
		t.Errorf("Accept-Ranges = %q, want bytes", rec.Header().Get("Accept-Ranges"))
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
		t.Errorf("Content-Disposition = %q", cd)
	}

	rec = do(h, "GET", "/api/files/download?root=data&path=big.bin",
		map[string]string{"Range": "bytes=9000-"})
	if rec.Code != http.StatusPartialContent || rec.Body.String() != body[9000:] {
		t.Errorf("resume: %d, %d bytes", rec.Code, rec.Body.Len())
	}

	rec = do(h, "GET", "/api/files/download?root=data&path=nope", nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing path: got %d, want 404", rec.Code)
	}
}
