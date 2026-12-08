package app_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/bcrypt"

	"followapi/internal/app"
	"followapi/internal/auth"
	"followapi/internal/config"
	"followapi/internal/dbx"
	"followapi/internal/notifications"
	"followapi/internal/store"
)

type testEnv struct {
	t   *testing.T
	cfg config.Config
	db  *dbx.DB
	app *app.App
	srv *httptest.Server
}

func newTestEnv(t *testing.T) *testEnv {
	return newTestEnvWith(t, nil)
}

func newTestEnvWith(t *testing.T, customize func(*config.Config)) *testEnv {
	t.Helper()
	cfg := config.Config{
		AppName:              "FollowUP-Test",
		AppEnv:               "testing",
		AppKey:               "test-secret-key-for-signed-downloads-32bytes",
		AppURL:               "http://127.0.0.1",
		Port:                 "0",
		WorkingTimezone:      "Asia/Baghdad",
		SwaggerEnabled:       true,
		DBConnection:         "sqlite",
		DBDatabase:           ":memory:",
		AllowedOrigins:       []string{"http://localhost:3000"},
		StorageRoot:          t.TempDir(),
		GithubWebhookSecret:  "gh-secret-123",
		RateLimitLoginPerMin: 1000,
		RateLimitAPIPerMin:   5000,
	}
	if customize != nil {
		customize(&cfg)
	}
	db, err := dbx.Open(cfg)
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.BootstrapSQLite(context.Background()); err != nil {
		t.Fatalf("bootstrap sqlite failed: %v", err)
	}
	a := app.New(cfg, db)
	a.Push.StartWorker()
	srv := httptest.NewServer(a.Router)
	cfg.AppURL = srv.URL

	// Rebuild app with live test server URL for avatar/download signed URLs
	a.Push.StopWorker()
	a = app.New(cfg, db)
	a.Push.StartWorker()
	srv.Config.Handler = a.Router

	t.Cleanup(func() {
		a.Push.StopWorker()
		srv.Close()
		_ = db.Close()
	})
	return &testEnv{t: t, cfg: cfg, db: db, app: a, srv: srv}
}

func (e *testEnv) seedUser(name, email, role, password string, teamID *int64, birthDate *string) int64 {
	e.t.Helper()
	hash, err := auth.HashPassword(password)
	if err != nil {
		e.t.Fatalf("hash failed: %v", err)
	}
	now := dbx.FormatDBTime(time.Now().UTC())
	res, err := e.db.ExecContext(context.Background(), `
		INSERT INTO users (name, email, role, preferred_locale, title, team_id, birth_date, active, password, created_at, updated_at)
		VALUES (?, ?, ?, 'ar', ?, ?, ?, 1, ?, ?, ?)
	`, name, email, role, role, teamID, birthDate, hash, now, now)
	if err != nil {
		e.t.Fatalf("seed user %s failed: %v", email, err)
	}
	id, _ := res.LastInsertId()
	_, _ = e.db.ExecContext(context.Background(), `INSERT INTO login_security (user_id, failed_logins, created_at, updated_at) VALUES (?, 0, ?, ?)`, id, now, now)
	return id
}

func (e *testEnv) seedTeam(name string, leadID *int64) int64 {
	e.t.Helper()
	now := dbx.FormatDBTime(time.Now().UTC())
	res, err := e.db.ExecContext(context.Background(), `INSERT INTO teams (name, lead_id, created_at, updated_at) VALUES (?, ?, ?, ?)`, name, leadID, now, now)
	if err != nil {
		e.t.Fatalf("seed team failed: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

type apiResp struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Code    string          `json:"code"`
	Data    json.RawMessage `json:"data"`
	Errors  map[string]any  `json:"errors"`
}

func (e *testEnv) req(method, path, token string, body any) (int, apiResp, []byte) {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rdr)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("http do %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var parsed apiResp
	_ = json.Unmarshal(raw, &parsed)
	return resp.StatusCode, parsed, raw
}

func (e *testEnv) login(identifier, password string) string {
	e.t.Helper()
	code, resp, raw := e.req("POST", "/api/v1/auth/login", "", map[string]any{
		"identifier": identifier,
		"password":   password,
	})
	if code != http.StatusOK || !resp.Success {
		e.t.Fatalf("login %s failed (%d): %s", identifier, code, string(raw))
	}
	var out struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(resp.Data, &out)
	if out.Token == "" {
		e.t.Fatalf("empty token on login for %s", identifier)
	}
	return out.Token
}

func TestDocsAndHealthAndLaravel2yBcryptAuth(t *testing.T) {
	e := newTestEnv(t)

	for _, path := range []string{"/", "/up", "/docs", "/docs/openapi.yaml"} {
		resp, err := http.Get(e.srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s expected 200, got %d", path, resp.StatusCode)
		}
	}

	// Simulate PHP Laravel $2y$ bcrypt hash stored in MySQL users table
	rawHash, err := bcrypt.GenerateFromPassword([]byte("SecretPass#123"), 10)
	if err != nil {
		t.Fatal(err)
	}
	php2y := "$2y$" + strings.TrimPrefix(string(rawHash), "$2a$")
	now := dbx.FormatDBTime(time.Now().UTC())
	res, err := e.db.ExecContext(context.Background(), `
		INSERT INTO users (name, email, role, preferred_locale, title, active, password, created_at, updated_at)
		VALUES ('CEO Laravel', 'ceo@example.com', 'ceo', 'ar', 'CEO', 1, ?, ?, ?)
	`, php2y, now, now)
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := res.LastInsertId()
	_, _ = e.db.ExecContext(context.Background(), `INSERT INTO login_security (user_id, failed_logins, created_at, updated_at) VALUES (?, 0, ?, ?)`, uid, now, now)

	// Login must work seamlessly with $2y$ hash
	tok := e.login("ceo@example.com", "SecretPass#123")

	code, meResp, _ := e.req("GET", "/api/v1/me", tok, nil)
	if code != 200 || !meResp.Success {
		t.Fatalf("GET /me expected 200, got %d", code)
	}
	var me map[string]any
	_ = json.Unmarshal(meResp.Data, &me)
	// Confirm explicit null keys per UserResource
	if _, hasNull := me["team_id"]; !hasNull {
		t.Fatalf("expected team_id key in /me user JSON")
	}

	// Register push subscription linked to session, then logout -> subscription removed!
	p256 := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x04}, 65))
	authKey := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x05}, 16))
	code, _, raw := e.req("POST", "/api/v1/me/push-subscriptions", tok, map[string]any{
		"endpoint": "https://fcm.googleapis.com/fcm/send/abc-123",
		"keys":     map[string]any{"p256dh": p256, "auth": authKey},
		"device":   "Pixel 9",
	})
	if code != 200 {
		t.Fatalf("push subscribe failed (%d): %s", code, string(raw))
	}
	var subCnt int
	_ = e.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM push_subscriptions WHERE user_id = ?`, uid).Scan(&subCnt)
	if subCnt != 1 {
		t.Fatalf("expected 1 push subscription, got %d", subCnt)
	}

	code, _, _ = e.req("POST", "/api/v1/auth/logout", tok, nil)
	if code != 200 {
		t.Fatalf("logout failed (%d)", code)
	}
	_ = e.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM push_subscriptions WHERE user_id = ?`, uid).Scan(&subCnt)
	if subCnt != 0 {
		t.Fatalf("expected 0 push subscriptions after logout, got %d", subCnt)
	}
	code, _, _ = e.req("GET", "/api/v1/auth/me", tok, nil)
	if code != 401 {
		t.Fatalf("expected 401 after logout, got %d", code)
	}
}

func TestLockoutUnlockAdvancedSettingsAndReadOnlyMode(t *testing.T) {
	e := newTestEnv(t)
	e.seedUser("CEO", "ceo@example.com", "ceo", "Password#1234", nil, nil)
	e.seedUser("Admin", "admin@example.com", "admin", "Password#1234", nil, nil)
	empID := e.seedUser("Emp", "emp@example.com", "employee", "Password#1234", nil, nil)

	adminTok := e.login("admin@example.com", "Password#1234")
	ceoTok := e.login("ceo@example.com", "Password#1234")
	empTok := e.login("emp@example.com", "Password#1234")

	// Default lock_after = 5: 5th attempt triggers lock (returns 422), 6th attempt returns 423 account_locked
	for i := 0; i < 6; i++ {
		code, _, _ := e.req("POST", "/api/v1/auth/login", "", map[string]any{
			"identifier": "emp@example.com",
			"password":   "wrong-pw",
		})
		if i < 5 && code != 422 {
			t.Fatalf("failed login #%d expected 422, got %d", i+1, code)
		}
		if i == 5 && code != 429 {
			t.Fatalf("6th failed login expected 429 lockout, got %d", code)
		}
	}

	// Admin unlocks emp
	code, _, raw := e.req("POST", fmt.Sprintf("/api/v1/admin/users/%d/unlock", empID), adminTok, nil)
	if code != 200 {
		t.Fatalf("unlock failed (%d): %s", code, string(raw))
	}
	_ = e.login("emp@example.com", "Password#1234")

	// CEO saves custom role & turns on read-only mode
	code, advGet, _ := e.req("GET", "/api/v1/admin/advanced", ceoTok, nil)
	if code != 200 {
		t.Fatalf("GET advanced failed: %d", code)
	}
	var advData map[string]any
	_ = json.Unmarshal(advGet.Data, &advData)
	rules := advData["rules"].(map[string]any)
	rules["read_only"] = map[string]any{"on": true, "message": "Maintenance window"}
	rules["roles"] = []any{
		map[string]any{
			"key":     "lead-helper",
			"base":    "lead",
			"color":   "progress",
			"name":    "مساعد قائد",
			"name_en": "Lead Helper",
			"actions": []string{"approve_done", "see_reports"},
			"pages":   []string{"projects"},
		},
	}

	code, _, raw = e.req("PUT", "/api/v1/admin/advanced", ceoTok, map[string]any{
		"rules": rules,
	})
	if code != 200 {
		t.Fatalf("PUT advanced failed (%d): %s", code, string(raw))
	}

	// Non-CEO write must return 423 in read-only mode
	code, _, _ = e.req("POST", "/api/v1/projects", adminTok, map[string]any{"name": "Blocked"})
	if code != 423 {
		t.Fatalf("expected 423 in read-only mode for admin POST, got %d", code)
	}
	// Bookkeeping route must bypass 423!
	code, _, _ = e.req("POST", "/api/v1/notifications/read-all", empTok, nil)
	if code != 200 {
		t.Fatalf("expected 200 for bookkeeping route during read-only, got %d", code)
	}
	// CEO still allowed in read-only mode
	code, _, _ = e.req("GET", "/api/v1/admin/advanced/history", ceoTok, nil)
	if code != 200 {
		t.Fatalf("expected 200 for advanced history, got %d", code)
	}
}

func TestProjectsTasksDependenciesBugsAndAttachments(t *testing.T) {
	e := newTestEnv(t)
	e.seedUser("CEO", "ceo@example.com", "ceo", "Password#1234", nil, nil)
	pmID := e.seedUser("PM", "pm@example.com", "pm", "Password#1234", nil, nil)
	empID := e.seedUser("Dev", "dev@example.com", "employee", "Password#1234", nil, nil)

	pmTok := e.login("pm@example.com", "Password#1234")
	empTok := e.login("dev@example.com", "Password#1234")

	// Create project
	code, pResp, raw := e.req("POST", "/api/v1/projects", pmTok, map[string]any{
		"name":        "FollowUP Go",
		"description": "Rewrite backend",
		"pm_id":       pmID,
		"start":       "2026-01-01",
		"end":         "2026-12-31",
		"priority":    "high",
		"member_ids":  []int64{empID},
	})
	if code != 201 {
		t.Fatalf("create project failed (%d): %s", code, string(raw))
	}
	var proj map[string]any
	_ = json.Unmarshal(pResp.Data, &proj)
	pid := int64(proj["id"].(float64))

	// Create 2 tasks
	code, t1Resp, raw := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", pid), pmTok, map[string]any{
		"title":       "Setup DB",
		"description": "Bootstrap schema",
		"assignee_id": empID,
		"priority":    "high",
	})
	if code != 201 {
		t.Fatalf("create task1 failed (%d): %s", code, string(raw))
	}
	var t1, t2 map[string]any
	_ = json.Unmarshal(t1Resp.Data, &t1)
	t1ID := int64(t1["id"].(float64))

	code, t2Resp, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", pid), pmTok, map[string]any{
		"title":       "Wire Router",
		"description": "Connect chi handlers",
		"assignee_id": empID,
		"priority":    "medium",
	})
	if code != 201 {
		t.Fatalf("create task2 failed: %d", code)
	}
	_ = json.Unmarshal(t2Resp.Data, &t2)
	t2ID := int64(t2["id"].(float64))

	// T2 depends on T1
	code, _, raw = e.req("PUT", fmt.Sprintf("/api/v1/tasks/%d/dependencies", t2ID), pmTok, map[string]any{
		"depends_on": []int64{t1ID},
	})
	if code != 200 {
		t.Fatalf("set dependency failed (%d): %s", code, string(raw))
	}
	// Cycle T1 depends on T2 must fail 422
	code, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/tasks/%d/dependencies", t1ID), pmTok, map[string]any{
		"depends_on": []int64{t2ID},
	})
	if code != 422 {
		t.Fatalf("expected 422 on dependency cycle, got %d", code)
	}
	// Moving T2 to completed while T1 open must fail 409
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d/status", t2ID), empTok, map[string]any{"status": "completed"})
	if code != 409 {
		t.Fatalf("expected 409 moving dependent task before blocker done, got %d", code)
	}
	// Employee requests approval on T1 -> outcome = approval_requested, then PM approves T1, then PM completes T2!
	code, m1Resp, raw := e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d/status", t1ID), empTok, map[string]any{"status": "completed"})
	if code != 200 {
		t.Fatalf("employee request completion on T1 failed (%d): %s", code, string(raw))
	}
	var m1 map[string]any
	_ = json.Unmarshal(m1Resp.Data, &m1)
	if m1["outcome"] != "approval_requested" {
		t.Fatalf("expected approval_requested on employee move to completed, got %v", m1["outcome"])
	}
	code, _, raw = e.req("POST", fmt.Sprintf("/api/v1/tasks/%d/approval", t1ID), pmTok, map[string]any{"approve": true})
	if code != 200 {
		t.Fatalf("PM approve T1 failed (%d): %s", code, string(raw))
	}
	code, _, raw = e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d/status", t2ID), pmTok, map[string]any{"status": "completed"})
	if code != 200 {
		t.Fatalf("move T2 completed after blocker approved failed (%d): %s", code, string(raw))
	}

	// Report & move bug
	code, bResp, raw := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/bugs", pid), empTok, map[string]any{
		"title":       "Null check missing",
		"description": "Panics on empty body",
		"severity":    "high",
		"priority":    "high",
		"assignee_id": empID,
	})
	if code != 201 {
		t.Fatalf("report bug failed (%d): %s", code, string(raw))
	}
	var bug map[string]any
	_ = json.Unmarshal(bResp.Data, &bug)
	bid := int64(bug["id"].(float64))

	// Assign bug via PATCH (auto-transitions reported -> assigned), then advance fixing -> testing -> closed
	code, assignResp, raw := e.req("PATCH", fmt.Sprintf("/api/v1/bugs/%d", bid), pmTok, map[string]any{"assignee_id": empID})
	if code != 200 {
		t.Fatalf("assign bug failed (%d): %s", code, string(raw))
	}
	var assignedBug map[string]any
	_ = json.Unmarshal(assignResp.Data, &assignedBug)
	if assignedBug["status"] != "assigned" {
		t.Fatalf("expected bug auto-assigned status, got %v", assignedBug["status"])
	}
	for _, nextStatus := range []string{"fixing", "testing", "closed"} {
		code, _, raw = e.req("PATCH", fmt.Sprintf("/api/v1/bugs/%d/status", bid), pmTok, map[string]any{"status": nextStatus})
		if code != 200 {
			t.Fatalf("bug move to %s failed (%d): %s", nextStatus, code, string(raw))
		}
	}
	// Reopen without note must 422
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/bugs/%d/status", bid), pmTok, map[string]any{"status": "reopened"})
	if code != 422 {
		t.Fatalf("expected 422 on bug reopen without note, got %d", code)
	}

	// Upload attachment & verify signed download URL
	var mbuf bytes.Buffer
	mw := multipart.NewWriter(&mbuf)
	fw, _ := mw.CreateFormFile("file", "notes.txt")
	_, _ = fw.Write([]byte("hello attachment payload"))
	_ = mw.Close()

	upReq, _ := http.NewRequest("POST", e.srv.URL+fmt.Sprintf("/api/v1/tasks/%d/attachments", t1ID), &mbuf)
	upReq.Header.Set("Authorization", "Bearer "+empTok)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upRes, err := http.DefaultClient.Do(upReq)
	if err != nil {
		t.Fatal(err)
	}
	defer upRes.Body.Close()
	if upRes.StatusCode != 201 {
		b, _ := io.ReadAll(upRes.Body)
		t.Fatalf("upload attachment failed (%d): %s", upRes.StatusCode, string(b))
	}
	var attWrap apiResp
	_ = json.NewDecoder(upRes.Body).Decode(&attWrap)
	var attObj map[string]any
	_ = json.Unmarshal(attWrap.Data, &attObj)
	dlURL := attObj["url"].(string)

	dlRes, err := http.Get(dlURL)
	if err != nil {
		t.Fatal(err)
	}
	defer dlRes.Body.Close()
	dlBytes, _ := io.ReadAll(dlRes.Body)
	if dlRes.StatusCode != 200 || string(dlBytes) != "hello attachment payload" {
		t.Fatalf("signed download failed (%d): %q", dlRes.StatusCode, string(dlBytes))
	}

	// Upload Markdown (.md) attachment -> 201 text/markdown, while script-bearing .md -> 422
	uploadMD := func(fname, body string) (*http.Response, []byte) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		part, _ := w.CreateFormFile("file", fname)
		_, _ = part.Write([]byte(body))
		_ = w.Close()
		req, _ := http.NewRequest("POST", e.srv.URL+fmt.Sprintf("/api/v1/tasks/%d/attachments", t1ID), &buf)
		req.Header.Set("Authorization", "Bearer "+empTok)
		req.Header.Set("Content-Type", w.FormDataContentType())
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, raw
	}
	mdBody := "# Release Notes\n\n- Accepted markdown attachment\n"
	mdRes, mdRaw := uploadMD("notes.md", mdBody)
	if mdRes.StatusCode != 201 {
		t.Fatalf("expected .md upload 201, got %d: %s", mdRes.StatusCode, string(mdRaw))
	}
	var mdWrap apiResp
	_ = json.Unmarshal(mdRaw, &mdWrap)
	var mdObj map[string]any
	_ = json.Unmarshal(mdWrap.Data, &mdObj)
	if mdObj["mime"] != "text/markdown" {
		t.Fatalf("expected text/markdown mime for .md, got %v", mdObj["mime"])
	}
	mdDL, err := http.Get(mdObj["url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	defer mdDL.Body.Close()
	mdGot, _ := io.ReadAll(mdDL.Body)
	if mdDL.StatusCode != 200 || string(mdGot) != mdBody {
		t.Fatalf("markdown download mismatch (%d): %q", mdDL.StatusCode, string(mdGot))
	}
	badMDRes, _ := uploadMD("evil.md", "<script>alert(1)</script>")
	if badMDRes.StatusCode != 422 {
		t.Fatalf("expected script-bearing .md to fail 422, got %d", badMDRes.StatusCode)
	}
}

func TestAvatarsChatCelebrationsTrialsMonitoringAdminSearchGithubReminders(t *testing.T) {
	e := newTestEnv(t)
	leadID := e.seedUser("Lead User", "lead@example.com", "lead", "Password#1234", nil, nil)
	teamID := e.seedTeam("Backend Team", &leadID)
	emptyTeamID := e.seedTeam("Empty Team", nil)
	_, _ = e.db.ExecContext(context.Background(), `UPDATE users SET team_id = ? WHERE id = ?`, teamID, leadID)

	ceoID := e.seedUser("CEO User", "ceo@example.com", "ceo", "Password#1234", nil, nil)
	mon1ID := e.seedUser("Monitor 1", "mon1@example.com", "monitor", "Password#1234", nil, nil)
	_ = e.seedUser("Monitor 2", "mon2@example.com", "monitor", "Password#1234", nil, nil)
	pmID := e.seedUser("PM User", "pm@example.com", "pm", "Password#1234", nil, nil)
	bday := "1996-02-29" // leap day birth date test!
	empID := e.seedUser("Ali Dev", "ali@example.com", "employee", "Password#1234", &teamID, &bday)

	ceoTok := e.login("ceo@example.com", "Password#1234")
	mon1Tok := e.login("mon1@example.com", "Password#1234")
	mon2Tok := e.login("mon2@example.com", "Password#1234")
	pmTok := e.login("pm@example.com", "Password#1234")
	empTok := e.login("ali@example.com", "Password#1234")
	leadTok := e.login("lead@example.com", "Password#1234")

	// 1. Avatar upload PNG -> serve EXIF-stripped JPEG -> delete
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for x := 0; x < 16; x++ {
		for y := 0; y < 16; y++ {
			img.Set(x, y, color.RGBA{20, 140, 220, 255})
		}
	}
	var abuf bytes.Buffer
	mw := multipart.NewWriter(&abuf)
	afw, _ := mw.CreateFormFile("file", "pic.png")
	_ = png.Encode(afw, img)
	_ = mw.Close()
	areq, _ := http.NewRequest("PUT", e.srv.URL+"/api/v1/me/avatar", &abuf)
	areq.Header.Set("Authorization", "Bearer "+empTok)
	areq.Header.Set("Content-Type", mw.FormDataContentType())
	ares, err := http.DefaultClient.Do(areq)
	if err != nil {
		t.Fatal(err)
	}
	defer ares.Body.Close()
	if ares.StatusCode != 200 {
		t.Fatalf("avatar upload failed: %d", ares.StatusCode)
	}
	var avWrap apiResp
	_ = json.NewDecoder(ares.Body).Decode(&avWrap)
	var avUser map[string]any
	_ = json.Unmarshal(avWrap.Data, &avUser)
	avURL := avUser["avatar_url"].(string)
	avGet, _ := http.Get(avURL)
	if avGet == nil || avGet.StatusCode != 200 {
		t.Fatalf("avatar fetch failed")
	}
	avGet.Body.Close()
	code, _, _ := e.req("DELETE", "/api/v1/me/avatar", empTok, nil)
	if code != 200 {
		t.Fatalf("delete own avatar failed: %d", code)
	}

	// 2. Celebrations (CEO sends to team, empty team returns 422, member sees & marks seen)
	code, _, _ = e.req("POST", "/api/v1/celebrations", ceoTok, map[string]any{
		"team_id": emptyTeamID,
		"kind":    "good",
	})
	if code != 422 {
		t.Fatalf("expected 422 on empty team celebration, got %d", code)
	}
	code, celResp, raw := e.req("POST", "/api/v1/celebrations", ceoTok, map[string]any{
		"team_id": teamID,
		"kind":    "big",
		"message": "Shipped Go API!",
	})
	if code != 201 {
		t.Fatalf("celebration failed (%d): %s", code, string(raw))
	}
	var cel map[string]any
	_ = json.Unmarshal(celResp.Data, &cel)
	if int(cel["sent_to"].(float64)) != 2 {
		t.Fatalf("expected celebration sent_to=2, got %v", cel["sent_to"])
	}
	code, mineResp, _ := e.req("GET", "/api/v1/me/celebrations", empTok, nil)
	if code != 200 {
		t.Fatalf("GET /me/celebrations failed: %d", code)
	}
	var mine []map[string]any
	_ = json.Unmarshal(mineResp.Data, &mine)
	if len(mine) != 1 {
		t.Fatalf("expected 1 unseen celebration, got %d", len(mine))
	}
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/celebrations/%v/seen", cel["id"]), empTok, nil)
	if code != 200 {
		t.Fatalf("mark celebration seen failed: %d", code)
	}

	// 3. Trials (monitor & ceo; monitors are creator isolated; others get 403)
	code, _, _ = e.req("GET", "/api/v1/trials", empTok, nil)
	if code != 403 {
		t.Fatalf("expected 403 for employee accessing trials, got %d", code)
	}
	code, _, _ = e.req("GET", "/api/v1/trials", ceoTok, nil)
	if code != 200 {
		t.Fatalf("expected 200 for CEO accessing trials, got %d", code)
	}
	code, trResp, raw := e.req("POST", "/api/v1/trials", mon1Tok, map[string]any{
		"name":       "Backend Cohort",
		"goal":       "Evaluate Go",
		"started_on": "2026-11-01",
	})
	if code != 201 {
		t.Fatalf("create trial team failed (%d): %s", code, string(raw))
	}
	var trTeam map[string]any
	_ = json.Unmarshal(trResp.Data, &trTeam)
	trID := int64(trTeam["id"].(float64))
	// Another monitor must get 404
	code, _, _ = e.req("GET", fmt.Sprintf("/api/v1/trials/%d", trID), mon2Tok, nil)
	if code != 404 {
		t.Fatalf("expected 404 for another monitor accessing trial team, got %d", code)
	}
	code, mResp, _ := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/members", trID), mon1Tok, map[string]any{
		"name":      "Omar",
		"specialty": "Go Developer",
		"joined_on": "2026-11-02",
	})
	if code != 201 {
		t.Fatalf("add trial member failed: %d", code)
	}
	var tmem map[string]any
	_ = json.Unmarshal(mResp.Data, &tmem)
	tmemID := int64(tmem["id"].(float64))
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/trials/members/%d/entries", tmemID), mon1Tok, map[string]any{"score": 5, "text": "Solid PRs"})
	if code != 201 {
		t.Fatalf("add trial entry failed: %d", code)
	}
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/trials/%d", trID), mon1Tok, map[string]any{"status": "ended"})
	if code != 200 {
		t.Fatalf("end trial failed: %d", code)
	}

	// 4. Monitor cannot assign ceo/admin in POST /admin/users, and gets 403 on PATCH /admin/users/{id}
	code, _, _ = e.req("POST", "/api/v1/admin/users", mon1Tok, map[string]any{
		"name":     "Blocked Admin",
		"email":    "bad@example.com",
		"role":     "admin",
		"password": "Password#1234",
	})
	if code != 422 {
		t.Fatalf("expected 422 when monitor creates admin, got %d", code)
	}
	code, crResp, raw := e.req("POST", "/api/v1/admin/users", mon1Tok, map[string]any{
		"name":     "New Tester",
		"email":    "tester@example.com",
		"role":     "employee",
		"password": "Password#1234",
	})
	if code != 201 {
		t.Fatalf("monitor create employee failed (%d): %s", code, string(raw))
	}
	var newUsr map[string]any
	_ = json.Unmarshal(crResp.Data, &newUsr)
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/admin/users/%v", newUsr["id"]), mon1Tok, map[string]any{"name": "Denied"})
	if code != 403 {
		t.Fatalf("expected 403 for monitor PATCH /admin/users/{id}, got %d", code)
	}

	// 5. Chat group + mention + Search
	code, grpResp, raw := e.req("POST", "/api/v1/chats/groups", pmTok, map[string]any{
		"name":       "Backend Guild",
		"member_ids": []int64{empID, leadID},
	})
	if code != 201 {
		t.Fatalf("create chat group failed (%d): %s", code, string(raw))
	}
	var grp map[string]any
	_ = json.Unmarshal(grpResp.Data, &grp)
	gkey := grp["key"].(string)
	code, _, raw = e.req("POST", fmt.Sprintf("/api/v1/chats/%s/messages", gkey), pmTok, map[string]any{
		"body":     "Hello @Ali review needed",
		"mentions": []int64{empID},
	})
	if code != 201 {
		t.Fatalf("send chat message failed (%d): %s", code, string(raw))
	}
	code, _, _ = e.req("GET", fmt.Sprintf("/api/v1/chats/%s/messages", gkey), empTok, nil)
	if code != 200 {
		t.Fatalf("read chat messages failed: %d", code)
	}

	code, srchResp, _ := e.req("GET", "/api/v1/search?q=Ali", leadTok, nil)
	if code != 200 {
		t.Fatalf("search failed: %d", code)
	}
	var srch map[string]any
	_ = json.Unmarshal(srchResp.Data, &srch)
	if hits, _ := srch["hits"].([]any); len(hits) == 0 {
		t.Fatalf("expected search for 'Ali' to match seeded employee, got %v", srch)
	}

	// 6. GitHub settings + HMAC webhook for merged PR mentioning task code
	code, pResp, _ := e.req("POST", "/api/v1/projects", pmTok, map[string]any{
		"name": "Alpha", "description": "GH test", "pm_id": pmID,
		"start": "2026-01-01", "end": "2026-12-31", "member_ids": []int64{empID},
	})
	var proj map[string]any
	_ = json.Unmarshal(pResp.Data, &proj)
	pid := int64(proj["id"].(float64))
	code, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/projects/%d/github", pid), pmTok, map[string]any{
		"enabled": true,
		"repos":   []string{"acme/followup"},
	})
	if code != 200 {
		t.Fatalf("save github settings failed: %d", code)
	}
	code, tResp, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", pid), pmTok, map[string]any{
		"title": "Fix push", "description": "desc", "assignee_id": empID,
		"due": "2026-11-23", "priority": "high",
	})
	var taskObj map[string]any
	_ = json.Unmarshal(tResp.Data, &taskObj)
	tid := int64(taskObj["id"].(float64))
	tcode := taskObj["code"].(string)

	whBody, _ := json.Marshal(map[string]any{
		"action":     "closed",
		"repository": map[string]any{"full_name": "acme/followup"},
		"pull_request": map[string]any{
			"number":    42,
			"title":     tcode + " implement webpush",
			"html_url":  "https://github.com/acme/followup/pull/42",
			"merged":    true,
			"state":     "closed",
			"merged_at": "2026-11-24T10:00:00Z",
			"head":      map[string]any{"ref": "feat/push"},
			"user":      map[string]any{"login": "alidev"},
		},
	})
	mac := hmac.New(sha256.New, []byte(e.cfg.GithubWebhookSecret))
	mac.Write(whBody)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	whReq, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/webhooks/github", bytes.NewReader(whBody))
	whReq.Header.Set("X-GitHub-Event", "pull_request")
	whReq.Header.Set("X-GitHub-Delivery", "deliv-1")
	whReq.Header.Set("X-Hub-Signature-256", sig)
	whRes, err := http.DefaultClient.Do(whReq)
	if err != nil || whRes.StatusCode != 200 {
		t.Fatalf("github webhook failed: %v", err)
	}
	whRes.Body.Close()

	code, giResp, _ := e.req("GET", fmt.Sprintf("/api/v1/tasks/%d/github", tid), empTok, nil)
	if code != 200 {
		t.Fatalf("GET task github items failed: %d", code)
	}
	var giRespObj map[string]any
	_ = json.Unmarshal(giResp.Data, &giRespObj)
	giItems, _ := giRespObj["items"].([]any)
	if en, _ := giRespObj["enabled"].(bool); !en || len(giItems) != 1 || giItems[0].(map[string]any)["state"] != "merged" {
		t.Fatalf("expected enabled=true with 1 merged github PR linked to %s, got %v", tcode, giRespObj)
	}

	// 7. Daily reminders on non-leap 2026-02-28 triggers birthday_today for 1996-02-29 + task_due_soon/overdue, and dedups on 2nd run
	stats1, err := e.app.Reminders.Send(context.Background(), "2026-02-28")
	if err != nil {
		t.Fatalf("reminders run 1 failed: %v", err)
	}
	if stats1["birthday_today"] == 0 {
		t.Fatalf("expected leap-day fallback birthday_today notifications on 2026-02-28, got %v", stats1)
	}
	stats2, err := e.app.Reminders.Send(context.Background(), "2026-02-28")
	if err != nil {
		t.Fatalf("reminders run 2 failed: %v", err)
	}
	if stats2["birthday_today"] != 0 || stats2["task_overdue"] != 0 {
		t.Fatalf("expected idempotent 0 new reminders on 2nd run, got %v", stats2)
	}

	// 8. Check performance, monitoring/CEO inbox, ratings, announcements, admin import/audit & reports
	code, _, _ = e.req("PUT", "/api/v1/performance/criteria", ceoTok, map[string]any{
		"items": []map[string]any{
			{"id": "c1", "name": "الالتزام", "name_en": "Discipline", "kind": "rating", "weight": 50},
			{"id": "c2", "name": "الإنجاز", "name_en": "Delivery", "kind": "metric", "metric": "done_rate", "weight": 50},
		},
	})
	if code != 200 {
		t.Fatalf("save criteria failed: %d", code)
	}
	code, _, _ = e.req("POST", "/api/v1/performance/criteria/approve", ceoTok, nil)
	if code != 200 {
		t.Fatalf("approve criteria failed: %d", code)
	}
	code, _, _ = e.req("GET", "/api/v1/performance?from=2026-01-01&to=2026-12-31", ceoTok, nil)
	if code != 200 {
		t.Fatalf("performance overview failed: %d", code)
	}

	// Monitoring: employee request -> monitor forwards -> CEO answers
	code, reqResp, raw := e.req("POST", "/api/v1/monitoring/notes", empTok, map[string]any{
		"kind":    "request",
		"subject": "Hardware",
		"title":   "Need test device",
		"body":    "Please provision Android test phone",
	})
	if code != 201 {
		t.Fatalf("create monitoring request failed (%d): %s", code, string(raw))
	}
	var monReq map[string]any
	_ = json.Unmarshal(reqResp.Data, &monReq)
	monReqID := int64(monReq["id"].(float64))
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/monitoring/requests/%d/forward", monReqID), mon1Tok, map[string]any{
		"forward_note": "Escalating to CEO",
	})
	if code != 200 {
		t.Fatalf("forward request failed: %d", code)
	}
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/ceo/inbox/%d/answer", monReqID), ceoTok, map[string]any{
		"state": "done",
		"reply": "Approved today",
	})
	if code != 200 {
		t.Fatalf("ceo answer inbox failed: %d", code)
	}

	// Ratings: CEO rates team & updates within 24h
	code, rtResp, raw := e.req("POST", fmt.Sprintf("/api/v1/teams/%d/ratings", teamID), ceoTok, map[string]any{
		"score":       5,
		"reason_type": "deadlines",
		"reason":      "Great deadline delivery",
	})
	if code != 201 {
		t.Fatalf("create team rating failed (%d): %s", code, string(raw))
	}
	var rtObj map[string]any
	_ = json.Unmarshal(rtResp.Data, &rtObj)
	code, _, _ = e.req("PATCH", fmt.Sprintf("/api/v1/ratings/%v", rtObj["id"]), ceoTok, map[string]any{
		"score":       4,
		"reason_type": "quality",
		"reason":      "Updated rating note",
	})
	if code != 200 {
		t.Fatalf("update rating within 24h failed: %d", code)
	}

	// Announcements
	code, annResp, _ := e.req("POST", "/api/v1/announcements", ceoTok, map[string]any{
		"title":     "Go Backend Live",
		"body":      "All endpoints migrated",
		"important": true,
	})
	if code != 201 {
		t.Fatalf("create announcement failed: %d", code)
	}
	var annObj map[string]any
	_ = json.Unmarshal(annResp.Data, &annObj)
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/announcements/%v/seen", annObj["id"]), empTok, nil)
	if code != 200 {
		t.Fatalf("mark announcement seen failed: %d", code)
	}

	// Admin dry_run import + audit check + health check matching frontend types
	code, impResp, _ := e.req("POST", "/api/v1/admin/users/import", ceoTok, map[string]any{
		"dry_run": true,
		"rows": []map[string]any{
			{"name": "Batch One", "email": "batch1@example.com", "role": "employee", "password": "Password#1234"},
		},
	})
	if code != 200 {
		t.Fatalf("dry_run import failed: %d", code)
	}
	var imp map[string]any
	_ = json.Unmarshal(impResp.Data, &imp)
	if impRows, _ := imp["rows"].([]any); len(impRows) != 1 || int(imp["skipped"].(float64)) != 0 {
		t.Fatalf("expected 1 valid import row with skipped=0, got %v", imp)
	}
	code, audResp, _ := e.req("GET", "/api/v1/audit", ceoTok, nil)
	if code != 200 {
		t.Fatalf("GET /audit failed: %d", code)
	}
	var audRows []map[string]any
	_ = json.Unmarshal(audResp.Data, &audRows)
	if len(audRows) == 0 {
		t.Fatalf("expected non-empty audit rows")
	}
	if tgt, ok := audRows[0]["target"].(map[string]any); !ok || tgt["type"] == "" {
		t.Fatalf("expected AuditEntry.target object on /audit, got %v", audRows[0])
	}
	audID := int64(audRows[0]["id"].(float64))
	code, audDetResp, _ := e.req("GET", fmt.Sprintf("/api/v1/audit/%d", audID), ceoTok, nil)
	if code != 200 {
		t.Fatalf("GET /audit/%d failed: %d", audID, code)
	}
	var audDet map[string]any
	_ = json.Unmarshal(audDetResp.Data, &audDet)
	if _, ok := audDet["target"].(map[string]any); !ok || audDet["related_by_actor"] == nil {
		t.Fatalf("expected top-level target + related_by_actor in AuditDetail, got %v", audDet)
	}

	_ = e.app.Notifications.Notify(context.Background(), []int64{ceoID}, "announcement_posted", notifications.About{ActorID: &pmID})
	code, _, _ = e.req("GET", "/api/v1/reports/overview", ceoTok, nil)
	if code != 200 {
		t.Fatalf("reports overview failed: %d", code)
	}
	code, hResp, _ := e.req("GET", "/api/v1/admin/health", ceoTok, nil)
	if code != 200 {
		t.Fatalf("admin health failed: %d", code)
	}
	var health map[string]any
	_ = json.Unmarshal(hResp.Data, &health)
	if _, ok := health["users_active"]; !ok || health["storage"] == nil {
		t.Fatalf("expected DataHealth users_active & storage fields, got %v", health)
	}
	code, _, _ = e.req("GET", "/api/v1/site/live", ceoTok, nil)
	if code != 200 {
		t.Fatalf("GET /site/live failed: %d", code)
	}
	code, _, _ = e.req("GET", "/api/v1/ceo/advanced", ceoTok, nil)
	if code != 200 {
		t.Fatalf("GET /ceo/advanced failed: %d", code)
	}
	_ = leadID
	_ = mon1ID
}

// Helper check so store.User is referenced cleanly if needed.
var _ = store.SystemRoles

func wsDialAndAuth(t *testing.T, srvURL, token string) (*websocket.Conn, error) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/api/v1/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		if err := conn.WriteJSON(map[string]any{"type": "auth", "token": token}); err != nil {
			conn.Close()
			return nil, err
		}
	}
	return conn, nil
}

func readWSEventsUntil(t *testing.T, conn *websocket.Conn, timeout time.Duration, pred func(ev map[string]any) bool) ([]map[string]any, bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var seen []map[string]any
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		_, raw, err := conn.ReadMessage()
		if err != nil {
			break
		}
		var ev map[string]any
		if json.Unmarshal(raw, &ev) == nil {
			seen = append(seen, ev)
			if pred(ev) {
				return seen, true
			}
		}
	}
	return seen, false
}

func TestWebSocketLiveEventsAndAuthCloseCodes(t *testing.T) {
	e := newTestEnv(t)
	e.app.WS.AuthTimeout = 120 * time.Millisecond
	e.app.WS.PingInterval = 150 * time.Millisecond

	leadID := e.seedUser("Lead WS", "leadws@example.com", "lead", "Password#1234", nil, nil)
	teamID := e.seedTeam("WS Team", &leadID)
	ceoID := e.seedUser("CEO WS", "ceows@example.com", "ceo", "Password#1234", nil, nil)
	pmID := e.seedUser("PM WS", "pmws@example.com", "pm", "Password#1234", nil, nil)
	empID := e.seedUser("Emp WS", "empws@example.com", "employee", "Password#1234", &teamID, nil)
	devID := e.seedUser("Dev WS", "devws@example.com", "employee", "Password#1234", nil, nil)
	_, _ = e.db.ExecContext(context.Background(), `UPDATE users SET team_id = ? WHERE id = ?`, teamID, leadID)

	ceoTok := e.login("ceows@example.com", "Password#1234")
	pmTok := e.login("pmws@example.com", "Password#1234")
	empTok := e.login("empws@example.com", "Password#1234")
	_ = ceoID
	_ = pmID

	// 1. Invalid token must close with custom code 4401
	badConn, err := wsDialAndAuth(t, e.srv.URL, "999|invalid-secret")
	if err != nil {
		t.Fatalf("dial bad ws: %v", err)
	}
	_ = badConn.SetReadDeadline(time.Now().Add(time.Second))
	_, _, badErr := badConn.ReadMessage()
	badConn.Close()
	var ce *websocket.CloseError
	if badErr == nil || !errors.As(badErr, &ce) || ce.Code != 4401 {
		t.Fatalf("expected WS close code 4401 for bad token, got: %v", badErr)
	}

	// 2. Missing auth frame within AuthTimeout must close
	noAuthConn, err := wsDialAndAuth(t, e.srv.URL, "")
	if err != nil {
		t.Fatalf("dial no-auth ws: %v", err)
	}
	_ = noAuthConn.SetReadDeadline(time.Now().Add(time.Second))
	_, _, noAuthErr := noAuthConn.ReadMessage()
	noAuthConn.Close()
	if noAuthErr == nil {
		t.Fatalf("expected WS close when no auth sent within timeout")
	}

	// 3. Connect PM and Employee over WebSocket
	pmConn, err := wsDialAndAuth(t, e.srv.URL, pmTok)
	if err != nil {
		t.Fatalf("dial pm ws: %v", err)
	}
	defer pmConn.Close()

	empConn, err := wsDialAndAuth(t, e.srv.URL, empTok)
	if err != nil {
		t.Fatalf("dial emp ws: %v", err)
	}
	defer empConn.Close()

	// Wait briefly until both clients register cleanly
	deadline := time.Now().Add(time.Second)
	for e.app.WS.ConnectedCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if e.app.WS.ConnectedCount() != 2 {
		t.Fatalf("expected 2 connected WS clients, got %d", e.app.WS.ConnectedCount())
	}

	// Test Ping frame reaches client cleanly
	pingCh := make(chan struct{}, 2)
	empConn.SetPingHandler(func(appData string) error {
		select {
		case pingCh <- struct{}{}:
		default:
		}
		return empConn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
	})

	// 4. Create group chat -> chat_changed sent to members
	code, grpResp, raw := e.req("POST", "/api/v1/chats/groups", pmTok, map[string]any{
		"name":       "WS Room",
		"member_ids": []int64{empID, leadID, devID},
	})
	if code != 201 {
		t.Fatalf("create group failed (%d): %s", code, string(raw))
	}
	var grp map[string]any
	_ = json.Unmarshal(grpResp.Data, &grp)
	gkey := grp["key"].(string)

	if evs, ok := readWSEventsUntil(t, empConn, time.Second, func(ev map[string]any) bool {
		return ev["type"] == "chat_changed" && ev["chat"] == gkey
	}); !ok {
		t.Fatalf("emp expected chat_changed on group create, saw: %v", evs)
	}
	if evs, ok := readWSEventsUntil(t, pmConn, time.Second, func(ev map[string]any) bool {
		return ev["type"] == "chat_changed" && ev["chat"] == gkey
	}); !ok {
		t.Fatalf("pm expected chat_changed on group create, saw: %v", evs)
	}

	// Wait > PingInterval so server queues a Ping frame, then confirm Ping handler fires on read
	time.Sleep(200 * time.Millisecond)

	// 5. Send message mentioning emp -> writer AND reader get chat_message, reader ALSO gets notification!
	code, _, raw = e.req("POST", fmt.Sprintf("/api/v1/chats/%s/messages", gkey), pmTok, map[string]any{
		"body":     "Ping @Emp WS",
		"mentions": []int64{empID},
	})
	if code != 201 {
		t.Fatalf("send chat msg failed (%d): %s", code, string(raw))
	}
	if evs, ok := readWSEventsUntil(t, pmConn, time.Second, func(ev map[string]any) bool {
		return ev["type"] == "chat_message" && ev["chat"] == gkey
	}); !ok {
		t.Fatalf("writer (pm) expected chat_message event, saw: %v", evs)
	}

	gotChatMsg, gotNotif := false, false
	_, _ = readWSEventsUntil(t, empConn, time.Second, func(ev map[string]any) bool {
		if ev["type"] == "chat_message" && ev["chat"] == gkey {
			gotChatMsg = true
		}
		if ev["type"] == "notification" {
			gotNotif = true
		}
		return gotChatMsg && gotNotif
	})
	if !gotChatMsg || !gotNotif {
		t.Fatalf("emp expected both chat_message (%v) and notification (%v)", gotChatMsg, gotNotif)
	}
	select {
	case <-pingCh:
	default:
		t.Fatalf("expected WebSocket ping frame on idle connection")
	}

	// 6. Mark read -> reader receives chat_read
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/chats/%s/read", gkey), empTok, nil)
	if code != 200 {
		t.Fatalf("mark read failed: %d", code)
	}
	if evs, ok := readWSEventsUntil(t, empConn, time.Second, func(ev map[string]any) bool {
		return ev["type"] == "chat_read" && ev["chat"] == gkey
	}); !ok {
		t.Fatalf("emp expected chat_read event, saw: %v", evs)
	}

	// 7. Update group removing empID -> removed old member (emp) MUST still get chat_changed!
	code, _, raw = e.req("PATCH", fmt.Sprintf("/api/v1/chats/%s", gkey), pmTok, map[string]any{
		"member_ids": []int64{leadID, devID},
	})
	if code != 200 {
		t.Fatalf("update group failed (%d): %s", code, string(raw))
	}
	if evs, ok := readWSEventsUntil(t, empConn, time.Second, func(ev map[string]any) bool {
		return ev["type"] == "chat_changed" && ev["chat"] == gkey
	}); !ok {
		t.Fatalf("removed old member expected chat_changed event, saw: %v", evs)
	}

	// 8. Celebration -> team member gets celebration event
	code, _, _ = e.req("POST", "/api/v1/celebrations", ceoTok, map[string]any{
		"team_id": teamID,
		"kind":    "good",
		"message": "WS celebration!",
	})
	if code != 201 {
		t.Fatalf("celebration failed: %d", code)
	}
	if evs, ok := readWSEventsUntil(t, empConn, time.Second, func(ev map[string]any) bool {
		return ev["type"] == "celebration"
	}); !ok {
		t.Fatalf("emp expected celebration event, saw: %v", evs)
	}

	// 9. Advanced settings change -> everyone gets site_live
	code, advGet, _ := e.req("GET", "/api/v1/admin/advanced", ceoTok, nil)
	if code != 200 {
		t.Fatalf("get advanced failed: %d", code)
	}
	var advData map[string]any
	_ = json.Unmarshal(advGet.Data, &advData)
	advRules := advData["rules"].(map[string]any)
	advRules["banner"] = map[string]any{"tone": "info", "text": "WS Live", "text_en": "WS Live", "roles": []string{"employee"}}
	code, _, raw = e.req("PUT", "/api/v1/admin/advanced", ceoTok, map[string]any{"rules": advRules})
	if code != 200 {
		t.Fatalf("save advanced failed (%d): %s", code, string(raw))
	}
	if evs, ok := readWSEventsUntil(t, empConn, time.Second, func(ev map[string]any) bool {
		return ev["type"] == "site_live"
	}); !ok {
		t.Fatalf("emp expected site_live event, saw: %v", evs)
	}

	// 10. Logout closes emp's live WS with code 4401!
	code, _, _ = e.req("POST", "/api/v1/auth/logout", empTok, nil)
	if code != 200 {
		t.Fatalf("logout failed: %d", code)
	}
	_ = empConn.SetReadDeadline(time.Now().Add(time.Second))
	_, _, outErr := empConn.ReadMessage()
	var outClose *websocket.CloseError
	if outErr == nil || !errors.As(outErr, &outClose) || outClose.Code != 4401 {
		t.Fatalf("expected 4401 close on logout, got: %v", outErr)
	}
}

func TestContractFixesParts1To3(t *testing.T) {
	e := newTestEnv(t)

	pw := "Password#1234"
	bEmp, bOut, bRep := "1995-03-10", "1994-03-03", "1992-07-07"
	ceoID := e.seedUser("CEO User", "ceo@example.com", "ceo", pw, nil, nil)
	adminID := e.seedUser("Admin User", "admin@example.com", "admin", pw, nil, nil)
	monID := e.seedUser("Monitor User", "mon@example.com", "monitor", pw, nil, nil)
	pmID := e.seedUser("PM User", "pm@example.com", "pm", pw, nil, nil)
	leadID := e.seedUser("Lead User", "lead@example.com", "lead", pw, nil, nil)
	empID := e.seedUser("Emp One", "emp1@example.com", "employee", pw, nil, &bEmp)
	outsiderID := e.seedUser("Outsider Two", "outsider@example.com", "employee", pw, nil, &bOut)
	reporterID := e.seedUser("Reporter Three", "rep@example.com", "employee", pw, nil, &bRep)

	ceoTok := e.login("ceo@example.com", pw)
	adminTok := e.login("admin@example.com", pw)
	monTok := e.login("mon@example.com", pw)
	pmTok := e.login("pm@example.com", pw)
	empTok := e.login("emp1@example.com", pw)
	_ = e.login("outsider@example.com", pw)
	repTok := e.login("rep@example.com", pw)

	// 1. Admin numeric parsing + team_joined note + lead notification + birth_date translated sentence + custom_role -> "role"
	code, tResp, raw := e.req("POST", "/api/v1/admin/teams", adminTok, map[string]any{
		"name":    "Platform Team",
		"name_en": "Platform",
		"lead_id": leadID,
	})
	if code != 201 {
		t.Fatalf("create team with lead_id failed (%d): %s", code, string(raw))
	}
	var teamObj map[string]any
	_ = json.Unmarshal(tResp.Data, &teamObj)
	teamID := int64(teamObj["id"].(float64))

	code, _, raw = e.req("PUT", "/api/v1/admin/settings", adminTok, map[string]any{"due_soon_days": 5})
	if code != 200 {
		t.Fatalf("PUT /admin/settings due_soon_days failed (%d): %s", code, string(raw))
	}

	code, badBirth, _ := e.req("POST", "/api/v1/admin/users", adminTok, map[string]any{
		"name": "Young", "email": "young@example.com", "role": "employee", "password": "Password#1234", "birth_date": "2020-01-01",
	})
	if code != 422 || badBirth.Message == "young" || badBirth.Message == "" {
		t.Fatalf("expected translated birth_date error, got code=%d msg=%q", code, badBirth.Message)
	}

	code, badCustomRole, _ := e.req("POST", "/api/v1/admin/users", adminTok, map[string]any{
		"name": "BadRole", "email": "badrole@example.com", "role": "employee", "custom_role": "nonexistent_key", "password": "Password#1234",
	})
	if code != 422 || fmt.Sprint(badCustomRole.Errors["role"]) == "" || badCustomRole.Errors["role"] == nil {
		t.Fatalf("expected custom_role error on field 'role', got code=%d errs=%v", code, badCustomRole.Errors)
	}

	code, nuResp, raw := e.req("POST", "/api/v1/admin/users", adminTok, map[string]any{
		"name": "Member Four", "email": "m4@example.com", "role": "employee", "team_id": teamID, "password": "Password#1234",
	})
	if code != 201 {
		t.Fatalf("create user with team_id failed (%d): %s", code, string(raw))
	}
	var nuObj map[string]any
	_ = json.Unmarshal(nuResp.Data, &nuObj)
	m4ID := int64(nuObj["id"].(float64))

	var leadJoinNote, m4JoinNote string
	_ = e.db.QueryRow(`SELECT JSON_EXTRACT(data, '$.note') FROM notifications WHERE user_id = ? AND kind = 'team_joined' ORDER BY id DESC LIMIT 1`, leadID).Scan(&leadJoinNote)
	_ = e.db.QueryRow(`SELECT JSON_EXTRACT(data, '$.note') FROM notifications WHERE user_id = ? AND kind = 'team_joined' ORDER BY id DESC LIMIT 1`, m4ID).Scan(&m4JoinNote)
	if !strings.Contains(leadJoinNote, "Platform Team") || !strings.Contains(m4JoinNote, "Platform Team") {
		t.Fatalf("expected team_joined note for lead (%q) and member (%q)", leadJoinNote, m4JoinNote)
	}
	m4Tok := e.login("m4@example.com", pw)
	_, m4NotifResp, _ := e.req("GET", "/api/v1/notifications", m4Tok, nil)
	var m4Notifs []map[string]any
	_ = json.Unmarshal(m4NotifResp.Data, &m4Notifs)
	foundTeamJoinID := false
	for _, n := range m4Notifs {
		if n["kind"] == "team_joined" && n["team_id"] != nil && int64(n["team_id"].(float64)) == teamID {
			foundTeamJoinID = true
		}
	}
	if !foundTeamJoinID {
		t.Fatalf("expected GET /notifications team_joined to carry team_id=%d, got %v", teamID, m4Notifs)
	}

	// 2. Bilingual CSV import roles
	code, csvResp, raw := e.req("POST", "/api/v1/admin/users/import", adminTok, map[string]any{
		"dry_run": true,
		"rows": []map[string]any{
			{"name": "A1", "email": "a1@example.com", "role": "مدير القسم", "password": "Password#1234"},
			{"name": "A2", "email": "a2@example.com", "role": "Department manager", "password": "Password#1234"},
			{"name": "A3", "email": "a3@example.com", "role": "مسؤول المتابعة والتقييم", "password": "Password#1234"},
			{"name": "A4", "email": "a4@example.com", "role": "قائد الفريق", "password": "Password#1234"},
		},
	})
	if code != 200 {
		t.Fatalf("bilingual csv import failed (%d): %s", code, string(raw))
	}
	var csvData map[string]any
	_ = json.Unmarshal(csvResp.Data, &csvData)
	if int(csvData["skipped"].(float64)) != 0 {
		t.Fatalf("expected 0 skipped bilingual CSV rows, got %v", csvData)
	}

	// 3. Project + cross-project task assignee auto-join + editing task whose assignee left project + BAD_STATE 409
	code, pResp, _ := e.req("POST", "/api/v1/projects", pmTok, map[string]any{
		"name": "CoreApp", "name_en": "CoreApp En", "description": "desc",
		"pm_id": pmID, "start": "2026-01-01", "end": "2026-12-31",
		"member_ids": []int64{empID, reporterID},
	})
	var pObj map[string]any
	_ = json.Unmarshal(pResp.Data, &pObj)
	pid := int64(pObj["id"].(float64))

	// Admin (and stopped account) cannot be assigned to a task, with the proper message (not "not a member")
	code, admAssign, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", pid), pmTok, map[string]any{
		"title": "Admin Task", "assignee_id": adminID,
	})
	if code != 422 || admAssign.Errors["assignee_id"] == nil || strings.Contains(admAssign.Message, "member") || strings.Contains(admAssign.Message, "أعضاء") {
		t.Fatalf("expected 422 assignee_id with invalid assignee message (not member), got code=%d msg=%q errs=%v", code, admAssign.Message, admAssign.Errors)
	}

	// Non-member outsider auto-joins project when assigned a task
	code, tk1Resp, raw := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", pid), pmTok, map[string]any{
		"title": "Outsider Task", "assignee_id": outsiderID, "due": "2026-03-01",
	})
	if code != 201 {
		t.Fatalf("create task for active outsider failed (%d): %s", code, string(raw))
	}
	var tk1 map[string]any
	_ = json.Unmarshal(tk1Resp.Data, &tk1)
	tk1ID := int64(tk1["id"].(float64))

	var memCnt, projNotifCnt int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM project_members WHERE project_id = ? AND user_id = ?`, pid, outsiderID).Scan(&memCnt)
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'project_added' AND project_id = ?`, outsiderID, pid).Scan(&projNotifCnt)
	if memCnt != 1 || projNotifCnt != 1 {
		t.Fatalf("expected outsider auto-added to project_members (%d) and notified project_added (%d)", memCnt, projNotifCnt)
	}

	// Mark tk1 done, remove outsider from project, create tk2 assigned to outsider removed -> editing tk2 title without changing assignee_id works!
	_, _ = e.db.Exec(`DELETE FROM project_members WHERE project_id = ? AND user_id = ?`, pid, outsiderID)
	code, _, raw = e.req("PATCH", fmt.Sprintf("/api/v1/tasks/%d", tk1ID), pmTok, map[string]any{
		"title":       "Outsider Task Updated",
		"assignee_id": outsiderID,
	})
	if code != 200 {
		t.Fatalf("expected editing task whose assignee left project to succeed when assignee_id unchanged, got %d: %s", code, string(raw))
	}

	// Dependency 409 uses BAD_STATE
	code, tk2Resp, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", pid), pmTok, map[string]any{
		"title": "Dependent Task", "assignee_id": empID,
	})
	var tk2 map[string]any
	_ = json.Unmarshal(tk2Resp.Data, &tk2)
	tk2ID := int64(tk2["id"].(float64))
	code, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/tasks/%d/dependencies", tk2ID), pmTok, map[string]any{
		"depends_on": []int64{tk1ID},
	})
	if code != 200 {
		t.Fatalf("set dependency failed: %d", code)
	}
	code, depErr, _ := e.req("POST", fmt.Sprintf("/api/v1/tasks/%d/status", tk2ID), empTok, map[string]any{
		"status": "completed",
	})
	if code != 409 || depErr.Code != "BAD_STATE" {
		t.Fatalf("expected 409 BAD_STATE on blocked dependency move, got code=%d errCode=%q", code, depErr.Code)
	}

	// 4. Reminders: birthday only to monitor/ceo with `due` (no `age`/`date`), task_overdue assignee-only deduped across days, bug_late dev+PM only
	_, _ = e.db.Exec(`INSERT INTO bugs (code, project_id, title, description, severity, priority, reported_by, assignee_id, due, status, created_at, updated_at) VALUES (?, ?, ?, '', 'major', 'high', ?, ?, ?, 'open', '2026-02-01 00:00:00', '2026-02-01 00:00:00')`,
		"BUG-99", pid, "Late Bug", reporterID, empID, "2026-02-15")

	_, err := e.app.Reminders.Send(context.Background(), "2026-03-03")
	if err != nil {
		t.Fatalf("reminders 2026-03-03 failed: %v", err)
	}
	// Repeat on next day 2026-03-04: same overdue task & bug with same due date must NOT re-notify!
	statsNext, err := e.app.Reminders.Send(context.Background(), "2026-03-04")
	if err != nil {
		t.Fatalf("reminders 2026-03-04 failed: %v", err)
	}
	if statsNext["task_overdue"] != 0 || statsNext["bug_late"] != 0 {
		t.Fatalf("expected 0 duplicate task_overdue/bug_late across days for same due date, got %v", statsNext)
	}

	// Verify task_overdue went to assignee only (NOT pmID)
	var pmTaskOverdue int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'task_overdue' AND task_id = ?`, pmID, tk1ID).Scan(&pmTaskOverdue)
	if pmTaskOverdue != 0 {
		t.Fatalf("expected PM NOT to receive task_overdue, got %d", pmTaskOverdue)
	}

	// Verify bug_late went to developer + PM, NOT reporterID
	var repBugLate, empBugLate, pmBugLate int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'bug_late'`, reporterID).Scan(&repBugLate)
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'bug_late'`, empID).Scan(&empBugLate)
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'bug_late'`, pmID).Scan(&pmBugLate)
	if repBugLate != 0 || empBugLate != 1 || pmBugLate != 1 {
		t.Fatalf("bug_late recipients wrong: reporter=%d dev=%d pm=%d", repBugLate, empBugLate, pmBugLate)
	}

	// Verify birthday_today for outsider (1994-03-03) went ONLY to monitor + ceo, with due and WITHOUT age/date
	var bOtherCnt int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE kind = 'birthday_today' AND user_id NOT IN (?, ?)`, ceoID, monID).Scan(&bOtherCnt)
	if bOtherCnt != 0 {
		t.Fatalf("expected birthday notifications ONLY for monitor & ceo, saw %d for others", bOtherCnt)
	}
	var bRaw string
	_ = e.db.QueryRow(`SELECT data FROM notifications WHERE kind = 'birthday_today' AND user_id = ? LIMIT 1`, monID).Scan(&bRaw)
	var bData map[string]any
	_ = json.Unmarshal([]byte(bRaw), &bData)
	if bData["due"] != "2026-03-03" || bData["age"] != nil || bData["date"] != nil {
		t.Fatalf("unexpected birthday payload: %v", bData)
	}

	// 5. GitHub switch FEATURE_OFF + {enabled:false, repos:[], items:[]} + PR webhook note
	code, advGet, _ := e.req("GET", "/api/v1/admin/advanced", ceoTok, nil)
	if code != 200 {
		t.Fatalf("get advanced failed: %d", code)
	}
	var advObj map[string]any
	_ = json.Unmarshal(advGet.Data, &advObj)
	rules := advObj["rules"].(map[string]any)

	// Saving identical rules produces NO history log
	_, hBeforeResp, _ := e.req("GET", "/api/v1/admin/advanced/history", ceoTok, nil)
	var hBefore []map[string]any
	_ = json.Unmarshal(hBeforeResp.Data, &hBefore)
	code, _, raw = e.req("PUT", "/api/v1/admin/advanced", ceoTok, map[string]any{"rules": rules})
	if code != 200 {
		t.Fatalf("save identical rules failed (%d): %s", code, string(raw))
	}
	_, hSameResp, _ := e.req("GET", "/api/v1/admin/advanced/history", ceoTok, nil)
	var hSame []map[string]any
	_ = json.Unmarshal(hSameResp.Data, &hSame)
	if len(hSame) != len(hBefore) {
		t.Fatalf("saving unchanged rules created spurious history entry: before=%d after=%d", len(hBefore), len(hSame))
	}

	// Turn github off + add banner, then remove banner (`nil`), and check history records banner removal!
	feats := rules["features"].(map[string]any)
	feats["github"] = false
	rules["banner"] = map[string]any{"tone": "info", "text": "Notice", "roles": []string{"employee"}}
	code, _, raw = e.req("PUT", "/api/v1/admin/advanced", ceoTok, map[string]any{"rules": rules})
	if code != 200 {
		t.Fatalf("save banner+github=false failed (%d): %s", code, string(raw))
	}
	rules["banner"] = nil
	code, _, raw = e.req("PUT", "/api/v1/admin/advanced", ceoTok, map[string]any{"rules": rules})
	if code != 200 {
		t.Fatalf("remove banner failed (%d): %s", code, string(raw))
	}
	_, hRmResp, _ := e.req("GET", "/api/v1/admin/advanced/history", ceoTok, nil)
	var hRm []map[string]any
	_ = json.Unmarshal(hRmResp.Data, &hRm)
	latestChanges := hRm[0]["changes"].([]any)
	if len(latestChanges) != 1 || latestChanges[0].(map[string]any)["key"] != "banner" {
		t.Fatalf("expected banner removal history change, got %v", latestChanges)
	}

	// GitHub off -> PUT returns 403 FEATURE_OFF, GET task/bug github returns {enabled:false, repos:[], items:[]}
	code, featErr, _ := e.req("PUT", fmt.Sprintf("/api/v1/projects/%d/github", pid), pmTok, map[string]any{
		"enabled": true, "repos": []string{"acme/app"},
	})
	if code != 403 || featErr.Code != "FEATURE_OFF" {
		t.Fatalf("expected 403 FEATURE_OFF when github feature off, got code=%d err=%q", code, featErr.Code)
	}
	code, ghOffResp, _ := e.req("GET", fmt.Sprintf("/api/v1/tasks/%d/github", tk1ID), empTok, nil)
	var ghOff map[string]any
	_ = json.Unmarshal(ghOffResp.Data, &ghOff)
	if code != 200 || ghOff["enabled"] != false {
		t.Fatalf("expected {enabled:false} when feature off, got code=%d body=%v", code, ghOff)
	}

	// Re-enable github feature and test PR merged note = "acme/app #77"
	feats["github"] = true
	_, _, _ = e.req("PUT", "/api/v1/admin/advanced", ceoTok, map[string]any{"rules": rules})
	code, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/projects/%d/github", pid), pmTok, map[string]any{
		"enabled": true, "repos": []string{"acme/app"},
	})
	if code != 200 {
		t.Fatalf("save project github settings failed: %d", code)
	}
	whBody, _ := json.Marshal(map[string]any{
		"action": "closed", "repository": map[string]any{"full_name": "acme/app"},
		"pull_request": map[string]any{
			"number": 77, "title": fmt.Sprintf("%v Fix bug", tk2["code"]),
			"html_url": "https://github.com/acme/app/pull/77", "merged": true, "state": "closed",
			"merged_at": "2026-03-04T12:00:00Z", "head": map[string]any{"ref": "main"}, "user": map[string]any{"login": "dev"},
		},
	})
	mac := hmac.New(sha256.New, []byte(e.cfg.GithubWebhookSecret))
	mac.Write(whBody)
	whReq, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/webhooks/github", bytes.NewReader(whBody))
	whReq.Header.Set("X-GitHub-Event", "pull_request")
	whReq.Header.Set("X-GitHub-Delivery", "deliv-contract-77")
	whReq.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if res, err := http.DefaultClient.Do(whReq); err != nil || res.StatusCode != 200 {
		t.Fatalf("github pr webhook failed: %v", err)
	}
	var prNotifNote string
	_ = e.db.QueryRow(`SELECT JSON_EXTRACT(data, '$.note') FROM notifications WHERE kind = 'github_pr_merged' ORDER BY id DESC LIMIT 1`).Scan(&prNotifNote)
	if !strings.Contains(prNotifNote, "acme/app #77") {
		t.Fatalf("expected github_pr_merged note 'acme/app #77', got %q", prNotifNote)
	}
	var pmGHNotif, empGHNotif int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'github_pr_merged' AND task_id = ?`, pmID, tk2ID).Scan(&pmGHNotif)
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'github_pr_merged' AND task_id = ?`, empID, tk2ID).Scan(&empGHNotif)
	if pmGHNotif != 0 || empGHNotif != 1 {
		t.Fatalf("expected github_pr_merged to notify assignee only (pm=%d emp=%d)", pmGHNotif, empGHNotif)
	}

	// 6. Search returns {q, hits}
	code, srchResp, _ := e.req("GET", "/api/v1/search?q=CoreApp", empTok, nil)
	var srchObj map[string]any
	_ = json.Unmarshal(srchResp.Data, &srchObj)
	hits, _ := srchObj["hits"].([]any)
	if code != 200 || len(hits) == 0 || hits[0].(map[string]any)["kind"] != "project" {
		t.Fatalf("expected {q, hits} with project hit, got code=%d body=%v", code, srchObj)
	}

	// 7. Monitoring share with user_ids & error key share_ids + seen allowed in read-only mode
	code, mnResp, raw := e.req("POST", "/api/v1/monitoring/notes", monTok, map[string]any{
		"kind": "problem", "title": "Observation", "body": "Checking progress",
	})
	if code != 201 {
		t.Fatalf("create monitoring note failed (%d): %s", code, string(raw))
	}
	var mnObj map[string]any
	_ = json.Unmarshal(mnResp.Data, &mnObj)
	mnID := int64(mnObj["id"].(float64))

	code, badShare, _ := e.req("POST", fmt.Sprintf("/api/v1/monitoring/notes/%d/share", mnID), monTok, map[string]any{
		"user_ids": []int64{},
	})
	if code != 422 || badShare.Errors["share_ids"] == nil {
		t.Fatalf("expected 422 with errors.share_ids, got code=%d errs=%v", code, badShare.Errors)
	}
	code, _, raw = e.req("POST", fmt.Sprintf("/api/v1/monitoring/notes/%d/share", mnID), monTok, map[string]any{
		"user_ids": []int64{empID},
	})
	if code != 200 {
		t.Fatalf("POST /monitoring/notes/share with user_ids failed (%d): %s", code, string(raw))
	}

	rules["read_only"] = map[string]any{"on": true, "message": "RO"}
	_, _, _ = e.req("PUT", "/api/v1/admin/advanced", ceoTok, map[string]any{"rules": rules})
	code, _, raw = e.req("POST", fmt.Sprintf("/api/v1/monitoring/notes/%d/seen", mnID), empTok, nil)
	if code != 200 {
		t.Fatalf("expected POST /monitoring/notes/%d/seen allowed in read-only mode, got %d: %s", mnID, code, string(raw))
	}
	rules["read_only"] = map[string]any{"on": false, "message": ""}
	_, _, _ = e.req("PUT", "/api/v1/admin/advanced", ceoTok, map[string]any{"rules": rules})

	// 8. Image attachment served with Content-Disposition: attachment
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, _ := mw.CreateFormFile("file", "pic.png")
	im := image.NewRGBA(image.Rect(0, 0, 4, 4))
	im.Set(0, 0, color.RGBA{R: 255, A: 255})
	_ = png.Encode(fw, im)
	_ = mw.Close()
	upReq, _ := http.NewRequest("POST", fmt.Sprintf("%s/api/v1/tasks/%d/attachments", e.srv.URL, tk1ID), &mpBuf)
	upReq.Header.Set("Authorization", "Bearer "+empTok)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upRes, err := http.DefaultClient.Do(upReq)
	if err != nil || upRes.StatusCode != 201 {
		t.Fatalf("upload image attachment failed: %v", err)
	}
	var attEnv struct {
		Data map[string]any `json:"data"`
	}
	_ = json.NewDecoder(upRes.Body).Decode(&attEnv)
	upRes.Body.Close()

	dlRes, err := http.Get(attEnv.Data["url"].(string))
	if err != nil || dlRes.StatusCode != 200 {
		t.Fatalf("download image attachment failed: %v", err)
	}
	dlRes.Body.Close()
	if cd := dlRes.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
		t.Fatalf("expected image Content-Disposition attachment, got %q", cd)
	}

	// 9. Failed login with unknown email omits actor_id & target.id in audit JSON, AND audit filter works beyond 500 newer rows!
	_, _, _ = e.req("POST", "/api/v1/auth/login", "", map[string]any{
		"identifier": "missing-user@example.com", "password": "wrong",
	})
	code, audResp, _ := e.req("GET", "/api/v1/audit?action=login_failed", adminTok, nil)
	if code != 200 {
		t.Fatalf("GET /audit failed: %d", code)
	}
	var audRows []map[string]any
	_ = json.Unmarshal(audResp.Data, &audRows)
	if len(audRows) == 0 {
		t.Fatalf("expected at least 1 login_failed audit row")
	}
	if _, hasActor := audRows[0]["actor_id"]; hasActor {
		t.Fatalf("expected nil actor_id to be omitted from audit JSON, got %v", audRows[0])
	}
	tgt := audRows[0]["target"].(map[string]any)
	if _, hasTID := tgt["id"]; hasTID {
		t.Fatalf("expected nil target.id to be omitted from audit JSON, got %v", tgt)
	}

	// Insert an old distinct row with IP, changes JSON, and known actor email, then bury it under 5,100 newer bulk rows!
	_, _ = e.db.Exec(`INSERT INTO audit_logs (actor_id, action, target_type, target_id, target_label, changes, ip, at) VALUES (?, 'user_changed', 'user', ?, 'Special Target', '[{"field":"job_title","from":"JuniorDev","to":"SeniorArch"}]', '198.51.100.77', '2026-01-01 00:00:00')`, pmID, empID)
	vals := make([]string, 0, 500)
	for i := 0; i < 500; i++ {
		vals = append(vals, fmt.Sprintf("(%d, 'user_changed', 'user', %d, 'bulk', '2026-03-04 12:00:00')", adminID, empID))
	}
	bulkSQL := `INSERT INTO audit_logs (actor_id, action, target_type, target_id, target_label, at) VALUES ` + strings.Join(vals, ",")
	for b := 0; b < 11; b++ {
		if _, err := e.db.Exec(bulkSQL); err != nil {
			t.Fatalf("bulk audit insert failed: %v", err)
		}
	}

	for _, tc := range []struct {
		name  string
		query string
	}{
		{"action_beyond_5000", "/api/v1/audit?action=login_failed"},
		{"q_email_beyond_5000", "/api/v1/audit?q=pm@example.com"},
		{"q_ip_beyond_5000", "/api/v1/audit?q=198.51.100.77"},
		{"q_changes_beyond_5000", "/api/v1/audit?q=SeniorArch"},
		{"q_action_words_beyond_5000", "/api/v1/audit?q=" + strings.ReplaceAll("failed sign-in", " ", "%20")},
	} {
		code, aResp, _ := e.req("GET", tc.query, adminTok, nil)
		var rows []map[string]any
		_ = json.Unmarshal(aResp.Data, &rows)
		if code != 200 || len(rows) == 0 {
			t.Fatalf("audit filter %s (%s) returned code=%d len=%d", tc.name, tc.query, code, len(rows))
		}
	}

	// 10. Reports overview tie-breaker sort is deterministic across calls
	_ = repTok
	code1, r1, _ := e.req("GET", "/api/v1/reports/overview", ceoTok, nil)
	code2, r2, _ := e.req("GET", "/api/v1/reports/overview", ceoTok, nil)
	if code1 != 200 || code2 != 200 || string(r1.Data) != string(r2.Data) {
		t.Fatalf("expected deterministic reports overview ordering, got codes=%d/%d", code1, code2)
	}
}

func TestChatReactionsHideDeleteSharedAndGifs(t *testing.T) {
	pw := "Password#1234"

	// Part A: Without GIF_API_KEY, endpoints return 503 GIFS_UNAVAILABLE cleanly
	eNoKey := newTestEnv(t)
	eNoKey.seedUser("U1", "u1@example.com", "employee", pw, nil, nil)
	u1TokNoKey := eNoKey.login("u1@example.com", pw)
	code, noKeyErr, _ := eNoKey.req("GET", "/api/v1/gifs/trending", u1TokNoKey, nil)
	if code != 503 || noKeyErr.Code != "GIFS_UNAVAILABLE" {
		t.Fatalf("expected 503 GIFS_UNAVAILABLE without GIF_API_KEY, got code=%d errCode=%q", code, noKeyErr.Code)
	}

	// Minimal valid 1x1 GIF89a payload
	validGif := []byte{
		'G', 'I', 'F', '8', '9', 'a', 1, 0, 1, 0, 0x80, 0, 0,
		0, 0, 0, 255, 255, 255, 0x2c, 0, 0, 0, 0, 1, 0, 1, 0, 0, 2, 2, 0x44, 1, 0, 0x3b,
	}
	var mockSrvURL string
	var sawSearchLangAr, sawRatingG bool
	gifDown := false
	mockGiphy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gifDown {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/files/g2.gif" {
			w.Header().Set("Content-Type", "image/gif")
			_, _ = w.Write(validGif)
			return
		}
		if r.URL.Query().Get("api_key") != "giphy-test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/trending":
			if r.URL.Query().Get("rating") == "g" {
				sawRatingG = true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":    "g1",
					"title": "Clapping",
					"images": map[string]any{
						"fixed_width_small": map[string]any{"url": mockSrvURL + "/files/g1-small.gif", "width": "100", "height": "80"},
					},
				}},
				"pagination": map[string]any{"total_count": 5, "count": 1, "offset": 0},
			})
		case "/search":
			if r.URL.Query().Get("rating") == "g" {
				sawRatingG = true
			}
			if r.URL.Query().Get("lang") == "ar" {
				sawSearchLangAr = true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":    "g2",
					"title": "Bravo",
					"images": map[string]any{
						"fixed_width_small": map[string]any{"url": mockSrvURL + "/files/g2-small.gif", "width": "120", "height": "90"},
					},
				}},
				"pagination": map[string]any{"total_count": 2, "count": 1, "offset": 1},
			})
		case "/g2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"id":     "g2",
					"title":  "Bravo!",
					"rating": "g",
					"images": map[string]any{
						"downsized": map[string]any{"url": mockSrvURL + "/files/g2.gif", "size": strconv.Itoa(len(validGif))},
					},
				},
			})
		case "/pg_gif":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"id":     "pg_gif",
					"title":  "Not G Rated",
					"rating": "pg-13",
					"images": map[string]any{
						"downsized": map[string]any{"url": mockSrvURL + "/files/g2.gif", "size": strconv.Itoa(len(validGif))},
					},
				},
			})
		case "/missing_gif":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockGiphy.Close()
	mockSrvURL = mockGiphy.URL

	e := newTestEnvWith(t, func(cfg *config.Config) {
		cfg.GifAPIKey = "giphy-test-key"
		cfg.GifAPIBase = mockGiphy.URL
	})
	ceoID := e.seedUser("CEO", "ceo@example.com", "ceo", pw, nil, nil)
	_ = e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	emp1ID := e.seedUser("Emp1", "emp1@example.com", "employee", pw, nil, nil)
	emp2ID := e.seedUser("Emp2", "emp2@example.com", "employee", pw, nil, nil)
	_ = e.seedUser("Outsider", "out@example.com", "employee", pw, nil, nil)

	ceoTok := e.login("ceo@example.com", pw)
	pmTok := e.login("pm@example.com", pw)
	emp1Tok := e.login("emp1@example.com", pw)
	emp2Tok := e.login("emp2@example.com", pw)
	outTok := e.login("out@example.com", pw)

	// Create group (pm manages, emp1 + emp2 + ceo members) and direct chat (emp1 + emp2)
	code, grpResp, raw := e.req("POST", "/api/v1/chats/groups", pmTok, map[string]any{
		"name":       "Chat Features Group",
		"member_ids": []int64{emp1ID, emp2ID, ceoID},
	})
	if code != 201 {
		t.Fatalf("create group failed (%d): %s", code, string(raw))
	}
	var grp map[string]any
	_ = json.Unmarshal(grpResp.Data, &grp)
	gkey := grp["key"].(string)

	code, dirResp, _ := e.req("POST", "/api/v1/chats/direct", emp1Tok, map[string]any{"user_id": emp2ID})
	var dir map[string]any
	_ = json.Unmarshal(dirResp.Data, &dir)
	dkey := dir["key"].(string)

	// Seed messages in group:
	// m1: emp1 sends link message (also for hide/delete/shared test + NBSP boundary)
	// m2: emp2 sends message with two PNGs, PDF, voice audio, and link punctuation edge cases
	// m3: emp1 sends empty message for GIF send & delete-for-everyone
	code, m1Resp, _ := e.req("POST", fmt.Sprintf("/api/v1/chats/%s/messages", gkey), emp1Tok, map[string]any{
		"body": "Check https://example.com/Go_(language). and www.follow.dev/path، plus https://example.com/nbsp\u00A0afterwords",
	})
	if code != 201 {
		t.Fatalf("send m1 failed: %d", code)
	}
	var m1 map[string]any
	_ = json.Unmarshal(m1Resp.Data, &m1)
	_ = m1["id"]

	code, m2Resp, _ := e.req("POST", fmt.Sprintf("/api/v1/chats/%s/messages", gkey), emp2Tok, map[string]any{
		"body": "Second message https://docs.example.org/spec",
	})
	var m2 map[string]any
	_ = json.Unmarshal(m2Resp.Data, &m2)
	m2ID := int64(m2["id"].(float64))

	code, m3Resp, _ := e.req("POST", fmt.Sprintf("/api/v1/chats/%s/messages", gkey), emp1Tok, map[string]any{
		"body": "Message to react and delete",
	})
	var m3 map[string]any
	_ = json.Unmarshal(m3Resp.Data, &m3)
	m3ID := int64(m3["id"].(float64))

	code, dmResp, _ := e.req("POST", fmt.Sprintf("/api/v1/chats/%s/messages", dkey), emp1Tok, map[string]any{
		"body": "Direct msg",
	})
	var dm map[string]any
	_ = json.Unmarshal(dmResp.Data, &dm)
	dmID := int64(dm["id"].(float64))

	// Upload PNG + PNG2 + PDF + Voice on m2 / m3
	uploadBytes := func(tok string, mid int64, fieldFile, fname string, data []byte, voiceJSON string) string {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		if voiceJSON != "" {
			_ = mw.WriteField("voice", voiceJSON)
		}
		fw, _ := mw.CreateFormFile(fieldFile, fname)
		_, _ = fw.Write(data)
		_ = mw.Close()
		req, _ := http.NewRequest("POST", fmt.Sprintf("%s/api/v1/messages/%d/attachments", e.srv.URL, mid), &buf)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != 201 {
			b, _ := io.ReadAll(res.Body)
			t.Fatalf("upload %s failed (%d): %s", fname, res.StatusCode, string(b))
		}
		var env apiResp
		_ = json.NewDecoder(res.Body).Decode(&env)
		res.Body.Close()
		var obj map[string]any
		_ = json.Unmarshal(env.Data, &obj)
		return obj["url"].(string)
	}

	var pngBuf bytes.Buffer
	im := image.NewRGBA(image.Rect(0, 0, 2, 2))
	im.Set(0, 0, color.RGBA{R: 255, A: 255})
	_ = png.Encode(&pngBuf, im)
	uploadBytes(emp2Tok, m2ID, "file", "shot.png", pngBuf.Bytes(), "")
	uploadBytes(emp2Tok, m2ID, "file", "shot2.png", pngBuf.Bytes(), "")
	uploadBytes(emp2Tok, m2ID, "file", "spec.pdf", []byte("%PDF-1.4\n..."), "")

	// Upload voice on its own message so m2 stays with png+pdf and mVoice has voice (must NOT appear in shared!)
	_, mvResp, _ := e.req("POST", fmt.Sprintf("/api/v1/chats/%s/messages", gkey), emp2Tok, map[string]any{"body": ""})
	var mv map[string]any
	_ = json.Unmarshal(mvResp.Data, &mv)
	mvID := int64(mv["id"].(float64))
	peaks := make([]int, 48)
	peaksBytes, _ := json.Marshal(map[string]any{"duration_s": 5.2, "peaks": peaks})
	uploadBytes(emp2Tok, mvID, "file", "voice.ogg", []byte("OggS\x00\x02audio"), string(peaksBytes))

	// 1. Reactions
	// Connect emp1 WebSocket to confirm live chat_message on reaction + delete
	emp1WS, wsErr := wsDialAndAuth(t, e.srv.URL, emp1Tok)
	if wsErr != nil {
		t.Fatalf("ws dial failed: %v", wsErr)
	}
	defer emp1WS.Close()

	// Invalid emoji cases -> 422 on emoji
	for _, bad := range []string{"", "hi", "12", "👍👍", "🇺🇸🇬🇧", strings.Repeat("👍", 9)} {
		code, rErr, _ := e.req("PUT", fmt.Sprintf("/api/v1/messages/%d/reaction", m3ID), emp1Tok, map[string]any{"emoji": bad})
		if code != 422 || rErr.Errors["emoji"] == nil {
			t.Fatalf("expected 422 on emoji %q, got code=%d errs=%v", bad, code, rErr.Errors)
		}
	}
	// Non-member -> 404
	code, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/messages/%d/reaction", m3ID), outTok, map[string]any{"emoji": "👍"})
	if code != 404 {
		t.Fatalf("expected 404 reaction from non-member, got %d", code)
	}

	// Newly expanded Unicode ranges & flag pairs -> 200
	for _, good := range []string{"🆕", "🆗", "🆙", "🇮🇶", "🀄", "Ⓜ️", "⤴️", "⤵️"} {
		code, rResp, raw := e.req("PUT", fmt.Sprintf("/api/v1/messages/%d/reaction", m3ID), emp1Tok, map[string]any{"emoji": good})
		if code != 200 {
			t.Fatalf("expected 200 for valid emoji %q, got code=%d raw=%s", good, code, string(raw))
		}
		var rm map[string]any
		_ = json.Unmarshal(rResp.Data, &rm)
		if rm["reactions"] == nil {
			t.Fatalf("expected reactions populated for %q", good)
		}
	}

	// emp1 -> 👍, pm -> 👍, emp2 -> ❤️ ; then emp1 replaces 👍 with 👨‍👩‍👧‍👦 (pm's 👍 stays older than ❤️!)
	_, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/messages/%d/reaction", m3ID), emp1Tok, map[string]any{"emoji": "👍"})
	_, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/messages/%d/reaction", m3ID), pmTok, map[string]any{"emoji": "👍"})
	_, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/messages/%d/reaction", m3ID), emp2Tok, map[string]any{"emoji": "❤️"})
	code, rxResp, raw := e.req("PUT", fmt.Sprintf("/api/v1/messages/%d/reaction", m3ID), emp1Tok, map[string]any{"emoji": "👨‍👩‍👧‍👦"})
	if code != 200 {
		t.Fatalf("reaction ZWJ replace failed (%d): %s", code, string(raw))
	}
	var rxMsg map[string]any
	_ = json.Unmarshal(rxResp.Data, &rxMsg)
	rxList, _ := rxMsg["reactions"].([]any)
	if len(rxList) != 3 || rxList[0].(map[string]any)["emoji"] != "👍" || rxList[1].(map[string]any)["emoji"] != "❤️" || rxList[2].(map[string]any)["emoji"] != "👨‍👩‍👧‍👦" {
		t.Fatalf("expected 3 reactions ordered oldest-first [👍, ❤️, 👨‍👩‍👧‍👦], got %v", rxList)
	}
	if _, ok := readWSEventsUntil(t, emp1WS, time.Second, func(ev map[string]any) bool {
		return ev["type"] == "chat_message" && ev["chat"] == gkey
	}); !ok {
		t.Fatalf("expected WS chat_message on reaction")
	}

	// Ensure reactions NEVER create notifications
	var rxNotif int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE chat_key = ?`, gkey).Scan(&rxNotif)
	if rxNotif != 0 {
		t.Fatalf("expected 0 notifications for reactions, got %d", rxNotif)
	}

	// Remove reaction with emoji: null; when all removed -> reactions omitted!
	_, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/messages/%d/reaction", m3ID), emp1Tok, map[string]any{"emoji": nil})
	_, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/messages/%d/reaction", m3ID), emp2Tok, map[string]any{"emoji": nil})
	_, clrResp, _ := e.req("PUT", fmt.Sprintf("/api/v1/messages/%d/reaction", m3ID), pmTok, map[string]any{"emoji": nil})
	var clrMsg map[string]any
	_ = json.Unmarshal(clrResp.Data, &clrMsg)
	if _, hasRx := clrMsg["reactions"]; hasRx {
		t.Fatalf("expected reactions key omitted when empty, got %v", clrMsg["reactions"])
	}

	// 2. GIF search, trending & send
	// Arabic trending/search passes lang=ar & rating=g
	code, trResp, raw := e.req("GET", "/api/v1/gifs/trending?limit=1", emp1Tok, nil)
	if code != 200 {
		t.Fatalf("GET /gifs/trending failed (%d): %s", code, string(raw))
	}
	var trObj map[string]any
	_ = json.Unmarshal(trResp.Data, &trObj)
	if trObj["next"] != "1" || len(trObj["items"].([]any)) != 1 || !sawRatingG {
		t.Fatalf("unexpected trending response (%v), sawRatingG=%v", trObj, sawRatingG)
	}

	code, srResp, _ := e.req("GET", "/api/v1/gifs/search?q=clap&limit=24&pos=1", emp1Tok, nil)
	var srObj map[string]any
	_ = json.Unmarshal(srResp.Data, &srObj)
	if code != 200 || srObj["next"] != nil || !sawSearchLangAr {
		t.Fatalf("unexpected search response (%v), sawLangAr=%v", srObj, sawSearchLangAr)
	}

	// Non-author cannot attach GIF (403); non-member -> 404; invalid/non-G gif_id -> 422 on gif_id
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/messages/%d/gif", m3ID), emp2Tok, map[string]any{"gif_id": "g2"})
	if code != 403 {
		t.Fatalf("expected 403 sending gif to another user's message, got %d", code)
	}
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/messages/%d/gif", m3ID), outTok, map[string]any{"gif_id": "g2"})
	if code != 404 {
		t.Fatalf("expected 404 sending gif as non-member, got %d", code)
	}
	code, badGifErr, _ := e.req("POST", fmt.Sprintf("/api/v1/messages/%d/gif", m3ID), emp1Tok, map[string]any{"gif_id": "missing_gif"})
	if code != 422 || badGifErr.Errors["gif_id"] == nil {
		t.Fatalf("expected 422 on gif_id for missing_gif, got code=%d errs=%v", code, badGifErr.Errors)
	}
	code, pgGifErr, _ := e.req("POST", fmt.Sprintf("/api/v1/messages/%d/gif", m3ID), emp1Tok, map[string]any{"gif_id": "pg_gif"})
	if code != 422 || pgGifErr.Errors["gif_id"] == nil {
		t.Fatalf("expected 422 on gif_id for non-G rating, got code=%d errs=%v", code, pgGifErr.Errors)
	}

	// Valid GIF send saves attachment locally & returns attachment JSON
	code, sgResp, raw := e.req("POST", fmt.Sprintf("/api/v1/messages/%d/gif", m3ID), emp1Tok, map[string]any{"gif_id": "g2"})
	if code != 201 {
		t.Fatalf("POST /messages/%d/gif failed (%d): %s", m3ID, code, string(raw))
	}
	var sgAtt map[string]any
	_ = json.Unmarshal(sgResp.Data, &sgAtt)
	gifDLURL := sgAtt["url"].(string)
	if sgAtt["mime"] != "image/gif" || !strings.HasSuffix(sgAtt["name"].(string), ".gif") {
		t.Fatalf("unexpected gif attachment object: %v", sgAtt)
	}

	// Disable GIFs or chat feature switch -> non-CEO 403 FEATURE_OFF, CEO still works!
	_, advGet, _ := e.req("GET", "/api/v1/admin/advanced", ceoTok, nil)
	var advData map[string]any
	_ = json.Unmarshal(advGet.Data, &advData)
	rules := advData["rules"].(map[string]any)
	feats := rules["features"].(map[string]any)
	feats["gifs"] = false
	_, _, _ = e.req("PUT", "/api/v1/admin/advanced", ceoTok, map[string]any{"rules": rules})
	code, gOffErr, _ := e.req("GET", "/api/v1/gifs/trending", emp1Tok, nil)
	if code != 403 || gOffErr.Code != "FEATURE_OFF" {
		t.Fatalf("expected 403 FEATURE_OFF when features.gifs=false, got code=%d errCode=%q", code, gOffErr.Code)
	}
	code, _, _ = e.req("GET", "/api/v1/gifs/trending", ceoTok, nil)
	if code != 200 {
		t.Fatalf("expected CEO exempt from features.gifs=false, got %d", code)
	}
	feats["gifs"] = true
	feats["chat"] = false
	_, _, _ = e.req("PUT", "/api/v1/admin/advanced", ceoTok, map[string]any{"rules": rules})
	code, chatOffErr, _ := e.req("GET", "/api/v1/gifs/search?q=clap", emp1Tok, nil)
	if code != 403 || chatOffErr.Code != "FEATURE_OFF" {
		t.Fatalf("expected 403 FEATURE_OFF when features.chat=false, got code=%d errCode=%q", code, chatOffErr.Code)
	}
	feats["chat"] = true
	_, _, _ = e.req("PUT", "/api/v1/admin/advanced", ceoTok, map[string]any{"rules": rules})

	// Cache serves previous trending/search while upstream is down; uncached query -> 503 GIFS_UNAVAILABLE
	gifDown = true
	code, cachedResp, _ := e.req("GET", "/api/v1/gifs/search?q=clap&limit=24&pos=1", emp1Tok, nil)
	if code != 200 || cachedResp.Data == nil {
		t.Fatalf("expected cached GIF search hit during upstream outage, got code=%d", code)
	}
	code, downErr, _ := e.req("GET", "/api/v1/gifs/search?q=offline-test", emp1Tok, nil)
	if code != 503 || downErr.Code != "GIFS_UNAVAILABLE" {
		t.Fatalf("expected 503 GIFS_UNAVAILABLE when upstream fails, got code=%d err=%q", code, downErr.Code)
	}
	gifDown = false

	// 3. Shared endpoint BEFORE hide/delete checks media (Bravo!.gif, shot.png, shot2.png in message DESC + upload ASC), files (spec.pdf), links, excluding voice!
	code, shResp, raw := e.req("GET", fmt.Sprintf("/api/v1/chats/%s/shared", gkey), emp1Tok, nil)
	if code != 200 {
		t.Fatalf("GET /shared failed (%d): %s", code, string(raw))
	}
	var sh map[string]any
	_ = json.Unmarshal(shResp.Data, &sh)
	shMedia := sh["media"].([]any)
	shFiles := sh["files"].([]any)
	shLinks := sh["links"].([]any)
	if len(shMedia) != 3 || len(shFiles) != 1 || len(shLinks) != 4 {
		t.Fatalf("expected 3 media, 1 file, 4 links (and 0 voice), got media=%d files=%d links=%d (%s)", len(shMedia), len(shFiles), len(shLinks), string(raw))
	}
	// Verify files within m2 keep natural upload order (shot.png before shot2.png) after Bravo!.gif from m3
	m2First := shMedia[1].(map[string]any)["file"].(map[string]any)["name"]
	m2Second := shMedia[2].(map[string]any)["file"].(map[string]any)["name"]
	if m2First != "shot.png" || m2Second != "shot2.png" {
		t.Fatalf("expected m2 media in upload order [shot.png, shot2.png], got [%v, %v]", m2First, m2Second)
	}
	// Check link punctuation, NBSP boundary & www normalization on m1 (oldest message; links inside m1 are in body order)
	lNbsp := shLinks[3].(map[string]any)
	lWWW := shLinks[2].(map[string]any)
	lParen := shLinks[1].(map[string]any)
	if lNbsp["link"] != "https://example.com/nbsp" {
		t.Fatalf("expected NBSP to end link cleanly, got %v", lNbsp)
	}
	if lWWW["link"] != "www.follow.dev/path" || lWWW["href"] != "https://www.follow.dev/path" {
		t.Fatalf("expected www normalization stripping Arabic comma, got %v", lWWW)
	}
	if lParen["link"] != "https://example.com/Go_(language)" {
		t.Fatalf("expected balanced parens preserved & trailing dot stripped, got %v", lParen)
	}
	// `?from=emp1ID` filters to emp1's shared items only
	code, shFromResp, _ := e.req("GET", fmt.Sprintf("/api/v1/chats/%s/shared?from=%d", gkey, emp1ID), emp1Tok, nil)
	var shFrom map[string]any
	_ = json.Unmarshal(shFromResp.Data, &shFrom)
	if code != 200 || len(shFrom["files"].([]any)) != 0 || len(shFrom["media"].([]any)) != 1 {
		t.Fatalf("expected filtered shared from emp1 to have 1 media and 0 files, got %v", shFrom)
	}

	// 4. Delete for me (`POST /messages/{id}/hide`)
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/messages/%d/hide", m2ID), outTok, nil)
	if code != 404 {
		t.Fatalf("expected 404 hide for non-member, got %d", code)
	}
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/messages/%d/hide", m2ID), emp1Tok, nil)
	if code != 200 {
		t.Fatalf("hide m2 failed: %d", code)
	}
	// emp1 no longer sees m2 in messages or shared; emp2 still does!
	_, msgs1Resp, _ := e.req("GET", fmt.Sprintf("/api/v1/chats/%s/messages", gkey), emp1Tok, nil)
	var msgs1 []map[string]any
	_ = json.Unmarshal(msgs1Resp.Data, &msgs1)
	for _, m := range msgs1 {
		if int64(m["id"].(float64)) == m2ID {
			t.Fatalf("expected hidden m2 absent from emp1's messages")
		}
	}
	_, msgs2Resp, _ := e.req("GET", fmt.Sprintf("/api/v1/chats/%s/messages", gkey), emp2Tok, nil)
	var msgs2 []map[string]any
	_ = json.Unmarshal(msgs2Resp.Data, &msgs2)
	foundM2ForEmp2 := false
	for _, m := range msgs2 {
		if int64(m["id"].(float64)) == m2ID {
			foundM2ForEmp2 = true
		}
	}
	if !foundM2ForEmp2 {
		t.Fatalf("expected m2 still visible to emp2 after emp1 hid it")
	}
	_, shAfterHideResp, _ := e.req("GET", fmt.Sprintf("/api/v1/chats/%s/shared", gkey), emp1Tok, nil)
	var shAfterHide map[string]any
	_ = json.Unmarshal(shAfterHideResp.Data, &shAfterHide)
	if len(shAfterHide["files"].([]any)) != 0 {
		t.Fatalf("expected m2's pdf excluded from emp1's /shared after hide, got %v", shAfterHide["files"])
	}

	// Hide mvID (latest) too -> emp1's last_message in /chats becomes m3 (and unread drops!)
	_, _, _ = e.req("POST", fmt.Sprintf("/api/v1/messages/%d/hide", mvID), emp1Tok, nil)
	_, convResp, _ := e.req("GET", "/api/v1/chats", emp1Tok, nil)
	var convs []map[string]any
	_ = json.Unmarshal(convResp.Data, &convs)
	for _, c := range convs {
		if c["key"] == gkey {
			lm := c["last_message"].(map[string]any)
			if int64(lm["id"].(float64)) != m3ID || int(c["unread"].(float64)) != 0 {
				t.Fatalf("expected gkey last_message=m3 (%d) & unread=0 for emp1 after hiding m2+mv, got lm=%v unread=%v", m3ID, lm["id"], c["unread"])
			}
		}
	}

	// 5. Delete for everyone (`DELETE /messages/{id}`)
	// React to m3 again so we confirm reactions are cleared too
	_, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/messages/%d/reaction", m3ID), emp2Tok, map[string]any{"emoji": "❤️"})

	// Non-group (direct) -> 403; regular member or outsider -> 403 / 404
	code, _, _ = e.req("DELETE", fmt.Sprintf("/api/v1/messages/%d", dmID), emp1Tok, nil)
	if code != 403 {
		t.Fatalf("expected 403 deleting direct message for everyone, got %d", code)
	}
	code, _, _ = e.req("DELETE", fmt.Sprintf("/api/v1/messages/%d", m3ID), emp1Tok, nil)
	if code != 403 {
		t.Fatalf("expected 403 deleting group message by non-manager, got %d", code)
	}
	code, _, _ = e.req("DELETE", fmt.Sprintf("/api/v1/messages/%d", m3ID), outTok, nil)
	if code != 404 {
		t.Fatalf("expected 404 deleting group message by non-member, got %d", code)
	}

	// Group manager (or CEO in group) deletes m3 -> returns deleted: true, body: "", files cleared, reaction cleared, file on disk gone!
	code, delResp, raw := e.req("DELETE", fmt.Sprintf("/api/v1/messages/%d", m3ID), pmTok, nil)
	if code != 200 {
		t.Fatalf("DELETE /messages/%d failed (%d): %s", m3ID, code, string(raw))
	}
	var delMsg map[string]any
	_ = json.Unmarshal(delResp.Data, &delMsg)
	if delMsg["deleted"] != true || delMsg["body"] != "" || len(delMsg["files"].([]any)) != 0 || delMsg["reactions"] != nil {
		t.Fatalf("unexpected deleted message payload: %v", delMsg)
	}
	// Repeating delete is idempotent
	code, _, _ = e.req("DELETE", fmt.Sprintf("/api/v1/messages/%d", m3ID), ceoTok, nil)
	if code != 200 {
		t.Fatalf("idempotent second DELETE failed: %d", code)
	}
	// Stored attachment URL now 404s AND reacting to deleted message returns 422!
	dlAfterDel, dlErr := http.Get(gifDLURL)
	if dlErr != nil || dlAfterDel.StatusCode != 404 {
		t.Fatalf("expected deleted message GIF attachment to return 404, got err=%v code=%v", dlErr, dlAfterDel)
	}
	dlAfterDel.Body.Close()
	code, rxDelErr, _ := e.req("PUT", fmt.Sprintf("/api/v1/messages/%d/reaction", m3ID), emp2Tok, map[string]any{"emoji": "👍"})
	if code != 422 {
		t.Fatalf("expected 422 reacting to deleted message, got %d (%v)", code, rxDelErr)
	}
}

func TestBatchBCChatMutePrefsTaskMentionsAndProjectEnd(t *testing.T) {
	pw := "Password#1234"
	vapidPriv, vapidPub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatalf("generate VAPID keys failed: %v", err)
	}
	var pushMu sync.Mutex
	pushHits := map[string]int{}
	pushSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pushMu.Lock()
		pushHits[r.URL.Path]++
		pushMu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSink.Close()

	e := newTestEnvWith(t, func(cfg *config.Config) {
		cfg.VAPIDPublicKey = vapidPub
		cfg.VAPIDPrivateKey = vapidPriv
		cfg.VAPIDSubject = "mailto:ops@example.com"
	})

	ceoID := e.seedUser("CEO", "ceo@example.com", "ceo", pw, nil, nil)
	monID := e.seedUser("Monitor", "mon@example.com", "monitor", pw, nil, nil)
	leadID := e.seedUser("Lead", "lead@example.com", "lead", pw, nil, nil)
	emp1ID := e.seedUser("Emp1", "emp1@example.com", "employee", pw, nil, nil)
	emp2ID := e.seedUser("Emp2", "emp2@example.com", "employee", pw, nil, nil)
	emp3ID := e.seedUser("Emp3", "emp3@example.com", "employee", pw, nil, nil)
	outID := e.seedUser("Outsider", "out@example.com", "employee", pw, nil, nil)
	_ = ceoID
	_ = monID

	ceoTok := e.login("ceo@example.com", pw)
	monTok := e.login("mon@example.com", pw)
	leadTok := e.login("lead@example.com", pw)
	emp1Tok := e.login("emp1@example.com", pw)
	emp2Tok := e.login("emp2@example.com", pw)
	_ = outID

	// 1. Lead allowed as project pm_id; POST /projects/{id}/end + permissions + BAD_STATE + note max
	code, pResp, raw := e.req("POST", "/api/v1/projects", ceoTok, map[string]any{
		"name":        "Lead Led Project",
		"description": "Tests lead PM & end",
		"pm_id":       leadID,
		"start":       "2026-01-01",
		"end":         "2026-12-31",
		"priority":    "high",
		"member_ids":  []int64{emp1ID, emp2ID, emp3ID},
	})
	if code != 201 {
		t.Fatalf("create project with lead pm_id failed (%d): %s", code, string(raw))
	}
	var proj map[string]any
	_ = json.Unmarshal(pResp.Data, &proj)
	pid := int64(proj["id"].(float64))

	// 2. Task comments mentions: CEO creates task assigned to emp1, emp1 comments mentioning emp2 + self + outsider
	code, tResp, raw := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", pid), ceoTok, map[string]any{
		"title":       "Verify comment mentions",
		"description": "Needs review",
		"assignee_id": emp1ID,
		"priority":    "high",
	})
	if code != 201 {
		t.Fatalf("create task failed (%d): %s", code, string(raw))
	}
	var taskObj map[string]any
	_ = json.Unmarshal(tResp.Data, &taskObj)
	tid := int64(taskObj["id"].(float64))

	code, c1Resp, raw := e.req("POST", fmt.Sprintf("/api/v1/tasks/%d/comments", tid), emp1Tok, map[string]any{
		"body":     "Ping @emp2 please check",
		"mentions": []int64{emp2ID, emp1ID, outID, emp2ID},
	})
	if code != 201 {
		t.Fatalf("create comment with mentions failed (%d): %s", code, string(raw))
	}
	var c1 map[string]any
	_ = json.Unmarshal(c1Resp.Data, &c1)
	c1Mentions, _ := c1["mentions"].([]any)
	if len(c1Mentions) != 1 || int64(c1Mentions[0].(float64)) != emp2ID {
		t.Fatalf("expected sanitized mentions=[%d], got %v", emp2ID, c1["mentions"])
	}

	// Comment with only self/outsider mentions omits mentions cleanly
	code, c2Resp, _ := e.req("POST", fmt.Sprintf("/api/v1/tasks/%d/comments", tid), emp2Tok, map[string]any{
		"body":     "Plain reply",
		"mentions": []int64{emp2ID, outID},
	})
	if code != 201 {
		t.Fatalf("create plain comment failed: %d", code)
	}
	var c2 map[string]any
	_ = json.Unmarshal(c2Resp.Data, &c2)
	if _, hasM := c2["mentions"]; hasM {
		t.Fatalf("expected empty filtered mentions omitted from POST response, got %v", c2["mentions"])
	}

	code, clResp, _ := e.req("GET", fmt.Sprintf("/api/v1/tasks/%d/comments", tid), emp1Tok, nil)
	if code != 200 {
		t.Fatalf("GET comments failed: %d", code)
	}
	var comments []map[string]any
	_ = json.Unmarshal(clResp.Data, &comments)
	if len(comments) != 2 || len(comments[0]["mentions"].([]any)) != 1 || comments[1]["mentions"] != nil {
		t.Fatalf("unexpected GET comments mentions shapes: %v", comments)
	}

	// Verify notifications from c1 (created by emp1):
	// emp2 -> 1x task_mention, 0x task_comment; lead/emp3/ceo -> 1x task_comment (plus c2 added later); emp1 -> 0 from c1!
	checkCount := func(uid int64, kind string) int {
		var n int
		_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND task_id = ? AND kind = ?`, uid, tid, kind).Scan(&n)
		return n
	}
	if checkCount(emp2ID, "task_mention") != 1 || checkCount(emp2ID, "task_comment") != 0 {
		t.Fatalf("expected emp2 to have 1 task_mention and 0 task_comment, got mention=%d comment=%d",
			checkCount(emp2ID, "task_mention"), checkCount(emp2ID, "task_comment"))
	}
	// lead, emp3, ceo should have 2 task_comment (c1 + c2), emp1 has 1 (only from c2)
	if checkCount(leadID, "task_comment") != 2 || checkCount(emp3ID, "task_comment") != 2 || checkCount(ceoID, "task_comment") != 2 || checkCount(emp1ID, "task_comment") != 1 {
		t.Fatalf("unexpected task_comment recipient counts: lead=%d emp3=%d ceo=%d emp1=%d",
			checkCount(leadID, "task_comment"), checkCount(emp3ID, "task_comment"), checkCount(ceoID, "task_comment"), checkCount(emp1ID, "task_comment"))
	}

	// End project: employee member -> 403; note > 300 -> 422; monitor -> 200 + event; repeat -> 409 BAD_STATE
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/projects/%d/end", pid), emp1Tok, map[string]any{})
	if code != 403 {
		t.Fatalf("expected 403 ending project as member employee, got %d", code)
	}
	code, endNoteErr, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/end", pid), monTok, map[string]any{"note": strings.Repeat("a", 301)})
	if code != 422 || endNoteErr.Errors["note"] == nil {
		t.Fatalf("expected 422 on note > 300 runes, got code=%d errs=%v", code, endNoteErr.Errors)
	}
	code, endResp, raw := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/end", pid), monTok, map[string]any{"note": "All milestones completed"})
	if code != 200 {
		t.Fatalf("monitor POST /projects/%d/end failed (%d): %s", pid, code, string(raw))
	}
	var endedProj map[string]any
	_ = json.Unmarshal(endResp.Data, &endedProj)
	if endedProj["state"] != "done" {
		t.Fatalf("expected state=done, got %v", endedProj["state"])
	}
	code, dupEndErr, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/end", pid), ceoTok, nil)
	if code != 409 || dupEndErr.Code != "BAD_STATE" {
		t.Fatalf("expected 409 BAD_STATE ending already done project, got code=%d err=%q", code, dupEndErr.Code)
	}

	// Empty body POST /projects/{id}/end as lead PM works on a fresh project
	code, p2Resp, _ := e.req("POST", "/api/v1/projects", ceoTok, map[string]any{
		"name": "Second Project", "description": "Empty end test", "pm_id": leadID, "start": "2026-02-01", "end": "2026-06-01", "member_ids": []int64{},
	})
	var p2 map[string]any
	_ = json.Unmarshal(p2Resp.Data, &p2)
	p2ID := int64(p2["id"].(float64))
	code, _, raw = e.req("POST", fmt.Sprintf("/api/v1/projects/%d/end", p2ID), leadTok, nil)
	if code != 200 {
		t.Fatalf("lead PM empty body POST /projects/%d/end failed (%d): %s", p2ID, code, string(raw))
	}

	// 3. Chat mute + chat_message preference + real push skipping
	pkey := fmt.Sprintf("p-%d", pid)

	// Invalid mute durations -> 422 on "for"
	for _, badBody := range []map[string]any{
		{},
		{"for": "2h"},
		{"for": 123},
	} {
		code, mErr, _ := e.req("PUT", fmt.Sprintf("/api/v1/chats/%s/mute", pkey), emp1Tok, badBody)
		if code != 422 || mErr.Errors["for"] == nil {
			t.Fatalf("expected 422 on for for %v, got code=%d errs=%v", badBody, code, mErr.Errors)
		}
	}
	// Non-member -> 404
	code, _, _ = e.req("PUT", fmt.Sprintf("/api/v1/chats/%s/mute", pkey), e.login("out@example.com", pw), map[string]any{"for": "8h"})
	if code != 404 {
		t.Fatalf("expected 404 mute for non-member, got %d", code)
	}

	// 8h mute -> muted: {until: ...}
	code, mu8Resp, raw := e.req("PUT", fmt.Sprintf("/api/v1/chats/%s/mute", pkey), emp1Tok, map[string]any{"for": "8h"})
	if code != 200 {
		t.Fatalf("mute 8h failed (%d): %s", code, string(raw))
	}
	var mu8Conv map[string]any
	_ = json.Unmarshal(mu8Resp.Data, &mu8Conv)
	mu8, ok := mu8Conv["muted"].(map[string]any)
	if !ok || mu8["until"] == nil || mu8["until"] == "" {
		t.Fatalf("expected muted.until for 8h mute, got %v", mu8Conv["muted"])
	}

	// always mute -> muted: {} (no until)
	code, muAlwaysResp, _ := e.req("PUT", fmt.Sprintf("/api/v1/chats/%s/mute", pkey), emp1Tok, map[string]any{"for": "always"})
	var muAlwaysConv map[string]any
	_ = json.Unmarshal(muAlwaysResp.Data, &muAlwaysConv)
	muAlways, ok := muAlwaysConv["muted"].(map[string]any)
	if code != 200 || !ok || len(muAlways) != 0 {
		t.Fatalf("expected muted: {} for always mute, got code=%d muted=%v", code, muAlwaysConv["muted"])
	}

	// Subscribe emp1 (muted always), emp2 (chat_message=false), and emp3 (active push!)
	seedSub := func(uid int64, path string) {
		k, _ := ecdh.P256().GenerateKey(rand.Reader)
		p256 := base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes())
		authBytes := make([]byte, 16)
		_, _ = rand.Read(authBytes)
		authSec := base64.RawURLEncoding.EncodeToString(authBytes)
		nowStr := dbx.FormatDBTime(time.Now().UTC())
		_, insErr := e.db.ExecContext(context.Background(), `
			INSERT INTO push_subscriptions (user_id, endpoint_hash, endpoint, p256dh, auth, device, created_at, last_used_at)
			VALUES (?, ?, ?, ?, ?, 'Chrome', ?, ?)
		`, uid, "hash-"+path, pushSink.URL+path, p256, authSec, nowStr, nowStr)
		if insErr != nil {
			t.Fatalf("seed push sub %s failed: %v", path, insErr)
		}
	}
	seedSub(emp1ID, "/sub/emp1")
	seedSub(emp2ID, "/sub/emp2")
	seedSub(emp3ID, "/sub/emp3")

	// emp2 disables chat_message push preference
	code, prefResp, raw := e.req("PUT", "/api/v1/notifications/preferences", emp2Tok, map[string]any{
		"chat_message": false,
		"task_mention": true,
	})
	if code != 200 {
		t.Fatalf("PUT notifications/preferences with chat_message failed (%d): %s", code, string(raw))
	}
	var prefs map[string]bool
	_ = json.Unmarshal(prefResp.Data, &prefs)
	if prefs["chat_message"] || !prefs["task_mention"] {
		t.Fatalf("unexpected saved preferences: %v", prefs)
	}

	// lead sends chat message mentioning emp1 (emp1 is muted -> gets mention push only; emp2 has chat_message=false -> 0 pushes; emp3 gets chat_message push!)
	code, _, raw = e.req("POST", fmt.Sprintf("/api/v1/chats/%s/messages", pkey), leadTok, map[string]any{
		"body":     "Hello everyone @emp1",
		"mentions": []int64{emp1ID},
	})
	if code != 201 {
		t.Fatalf("send chat message failed (%d): %s", code, string(raw))
	}

	// Wait briefly for background push workers (up to 1.5s)
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		pushMu.Lock()
		h1, h3 := pushHits["/sub/emp1"], pushHits["/sub/emp3"]
		pushMu.Unlock()
		if h1 >= 1 && h3 >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Give any stray worker delivery a moment to settle
	time.Sleep(100 * time.Millisecond)
	pushMu.Lock()
	h1, h2, h3 := pushHits["/sub/emp1"], pushHits["/sub/emp2"], pushHits["/sub/emp3"]
	pushMu.Unlock()
	if h1 != 1 || h2 != 0 || h3 != 1 {
		t.Fatalf("expected push hits emp1=1 (mention only while muted), emp2=0 (chat_message=false), emp3=1, got emp1=%d emp2=%d emp3=%d", h1, h2, h3)
	}

	// Confirm unread STILL counts for muted emp1 in GET /chats while muted!
	_, convsResp, _ := e.req("GET", "/api/v1/chats", emp1Tok, nil)
	var convList []map[string]any
	_ = json.Unmarshal(convsResp.Data, &convList)
	foundMutedProj := false
	for _, c := range convList {
		if c["key"] == pkey {
			foundMutedProj = true
			if int(c["unread"].(float64)) != 1 || c["muted"] == nil {
				t.Fatalf("expected unread=1 and muted present on %s, got %v", pkey, c)
			}
		}
	}
	if !foundMutedProj {
		t.Fatalf("missing %s from emp1 conversations", pkey)
	}

	// Expired mute omitted automatically, and unmute (`for: null`) clears mute
	pastStr := dbx.FormatDBTime(time.Now().UTC().Add(-time.Hour))
	_, _ = e.db.Exec(`UPDATE chat_mutes SET until = ? WHERE chat_key = ? AND user_id = ?`, pastStr, pkey, emp1ID)
	_, convsExpResp, _ := e.req("GET", "/api/v1/chats", emp1Tok, nil)
	var convExpList []map[string]any
	_ = json.Unmarshal(convsExpResp.Data, &convExpList)
	for _, c := range convExpList {
		if c["key"] == pkey && c["muted"] != nil {
			t.Fatalf("expected expired mute omitted, got %v", c["muted"])
		}
	}

	code, unmResp, _ := e.req("PUT", fmt.Sprintf("/api/v1/chats/%s/mute", pkey), emp1Tok, map[string]any{"for": nil})
	var unmConv map[string]any
	_ = json.Unmarshal(unmResp.Data, &unmConv)
	if code != 200 || unmConv["muted"] != nil {
		t.Fatalf("expected muted omitted after unmute null, got code=%d muted=%v", code, unmConv["muted"])
	}
}

func TestSearchTeamsAndExactCodes(t *testing.T) {
	pw := "Password#1234"
	e := newTestEnv(t)

	_ = e.seedUser("CEO", "ceo@example.com", "ceo", pw, nil, nil)
	_ = e.seedUser("Monitor", "mon@example.com", "monitor", pw, nil, nil)
	pmID := e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	_ = e.seedUser("Admin", "admin@example.com", "admin", pw, nil, nil)
	lead1ID := e.seedUser("قائد التصميم", "lead1@example.com", "lead", pw, nil, nil)
	lead2ID := e.seedUser("قائد الواجهة", "lead2@example.com", "lead", pw, nil, nil)
	_, _ = e.db.Exec(`UPDATE users SET name_en = 'Design Lead' WHERE id = ?`, lead1ID)

	adminTok := e.login("admin@example.com", pw)
	ceoTok := e.login("ceo@example.com", pw)
	monTok := e.login("mon@example.com", pw)
	pmTok := e.login("pm@example.com", pw)

	// Create 2 named teams + 8 more matching teams to verify cap at 8
	mkTeam := func(ar, en string, lid *int64) int64 {
		code, resp, raw := e.req("POST", "/api/v1/admin/teams", adminTok, map[string]any{
			"name": ar, "name_en": en, "lead_id": lid,
		})
		if code != 201 {
			t.Fatalf("create team %q failed (%d): %s", ar, code, string(raw))
		}
		var obj map[string]any
		_ = json.Unmarshal(resp.Data, &obj)
		return int64(obj["id"].(float64))
	}
	t1ID := mkTeam("فريق التصميم", "Design Team", &lead1ID)
	t2ID := mkTeam("فريق الواجهة", "Frontend Team", &lead2ID)
	for i := 3; i <= 10; i++ {
		mkTeam(fmt.Sprintf("فريق توسع %d", i), fmt.Sprintf("Expansion Team %d", i), nil)
	}

	emp1ID := e.seedUser("Emp1", "emp1@example.com", "employee", pw, &t1ID, nil)
	_ = e.seedUser("Emp2", "emp2@example.com", "employee", pw, &t2ID, nil)

	lead1Tok := e.login("lead1@example.com", pw)
	emp1Tok := e.login("emp1@example.com", pw)

	// CEO, monitor, PM (dept manager), admin see all teams matching "فريق" (capped at 8)
	for _, tok := range []string{ceoTok, monTok, pmTok, adminTok} {
		code, resp, _ := e.req("GET", "/api/v1/search?q="+url.QueryEscape("فريق"), tok, nil)
		if code != 200 {
			t.Fatalf("search failed: %d", code)
		}
		var sr map[string]any
		_ = json.Unmarshal(resp.Data, &sr)
		teamCount := 0
		for _, h := range sr["hits"].([]any) {
			hm := h.(map[string]any)
			if hm["kind"] == "team" {
				teamCount++
			}
		}
		if teamCount != 8 {
			t.Fatalf("expected 8 team hits (capped) for privileged role, got %d", teamCount)
		}
	}

	// English search returns {kind:"team", id, title, title_en, context, context_en}
	code, desResp, _ := e.req("GET", "/api/v1/search?q=Design", ceoTok, nil)
	var desObj map[string]any
	_ = json.Unmarshal(desResp.Data, &desObj)
	var teamHit map[string]any
	for _, h := range desObj["hits"].([]any) {
		hm := h.(map[string]any)
		if hm["kind"] == "team" && int64(hm["id"].(float64)) == t1ID {
			teamHit = hm
		}
	}
	if code != 200 || teamHit == nil || teamHit["title"] != "فريق التصميم" || teamHit["title_en"] != "Design Team" ||
		teamHit["context"] != "قائد التصميم" || teamHit["context_en"] != "Design Lead" {
		t.Fatalf("unexpected team hit shape: %v", teamHit)
	}

	// Employee & lead see ONLY their own team (and never another team)
	for _, tok := range []string{emp1Tok, lead1Tok} {
		code, rResp, _ := e.req("GET", "/api/v1/search?q="+url.QueryEscape("فريق"), tok, nil)
		var obj map[string]any
		_ = json.Unmarshal(rResp.Data, &obj)
		var gotIDs []int64
		for _, h := range obj["hits"].([]any) {
			hm := h.(map[string]any)
			if hm["kind"] == "team" {
				gotIDs = append(gotIDs, int64(hm["id"].(float64)))
			}
		}
		if code != 200 || len(gotIDs) != 1 || gotIDs[0] != t1ID {
			t.Fatalf("expected only own team %d for non-privileged role, got %v", t1ID, gotIDs)
		}
		// Searching explicitly for Frontend Team returns zero team hits
		_, r2Resp, _ := e.req("GET", "/api/v1/search?q=Frontend", tok, nil)
		var obj2 map[string]any
		_ = json.Unmarshal(r2Resp.Data, &obj2)
		for _, h := range obj2["hits"].([]any) {
			if h.(map[string]any)["kind"] == "team" && int64(h.(map[string]any)["id"].(float64)) == t2ID {
				t.Fatalf("non-privileged user should not see team %d", t2ID)
			}
		}
	}

	// Exact code search guarantees PRJ-1 / TSK-1 are returned even when >8 tasks match prefix "TSK-1"
	code, pResp, raw := e.req("POST", "/api/v1/projects", pmTok, map[string]any{
		"name": "Alpha Project", "description": "Code search", "pm_id": pmID,
		"start": "2026-01-01", "end": "2026-12-31", "member_ids": []int64{emp1ID},
	})
	if code != 201 {
		t.Fatalf("create project failed (%d): %s", code, string(raw))
	}
	var proj map[string]any
	_ = json.Unmarshal(pResp.Data, &proj)
	pid := int64(proj["id"].(float64))
	pCode := proj["code"].(string)

	var firstTaskCode string
	for i := 1; i <= 12; i++ {
		title := fmt.Sprintf("Task number %d", i)
		if i > 1 {
			title = fmt.Sprintf("Blocked on %s part %d", firstTaskCode, i)
		}
		c, tResp, r := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/tasks", pid), pmTok, map[string]any{
			"title": title, "assignee_id": emp1ID, "priority": "medium",
		})
		if c != 201 {
			t.Fatalf("create task %d failed (%d): %s", i, c, string(r))
		}
		if i == 1 {
			var tm map[string]any
			_ = json.Unmarshal(tResp.Data, &tm)
			firstTaskCode = tm["code"].(string)
		}
	}

	// Search lowercase exact task code -> firstTaskCode must be present & ranked first despite 11 newer tasks mentioning it in title!
	code, tSrchResp, _ := e.req("GET", "/api/v1/search?q="+strings.ToLower(firstTaskCode), emp1Tok, nil)
	var tSrch map[string]any
	_ = json.Unmarshal(tSrchResp.Data, &tSrch)
	var gotFirstCode string
	for _, h := range tSrch["hits"].([]any) {
		hm := h.(map[string]any)
		if hm["kind"] == "task" {
			gotFirstCode = hm["code"].(string)
			break
		}
	}
	if code != 200 || gotFirstCode != firstTaskCode {
		t.Fatalf("expected exact code hit %q ranked first, got %q (hits=%v)", firstTaskCode, gotFirstCode, tSrch["hits"])
	}

	// Search project code "PRJ-1" -> returns project
	_, pSrchResp, _ := e.req("GET", "/api/v1/search?q="+strings.ToLower(pCode), emp1Tok, nil)
	var pSrch map[string]any
	_ = json.Unmarshal(pSrchResp.Data, &pSrch)
	foundProj := false
	for _, h := range pSrch["hits"].([]any) {
		hm := h.(map[string]any)
		if hm["kind"] == "project" && hm["code"] == pCode {
			foundProj = true
		}
	}
	if !foundProj {
		t.Fatalf("expected project %q hit when searching exact code", pCode)
	}
}

func TestCompletedProjectNotesAndClosingPDFsAndMultiFactorRatings(t *testing.T) {
	pw := "Password#1234"
	e := newTestEnv(t)

	_ = e.seedUser("CEO", "ceo@example.com", "ceo", pw, nil, nil)
	monID := e.seedUser("Monitor", "mon@example.com", "monitor", pw, nil, nil)
	pmID := e.seedUser("PM", "pm@example.com", "pm", pw, nil, nil)
	leadID := e.seedUser("Lead", "lead@example.com", "lead", pw, nil, nil)
	empID := e.seedUser("Emp", "emp@example.com", "employee", pw, nil, nil)
	_ = e.seedUser("Admin", "admin@example.com", "admin", pw, nil, nil)
	_ = e.seedUser("Outsider", "out@example.com", "employee", pw, nil, nil)

	adminTok := e.login("admin@example.com", pw)
	ceoTok := e.login("ceo@example.com", pw)
	monTok := e.login("mon@example.com", pw)
	pmTok := e.login("pm@example.com", pw)
	empTok := e.login("emp@example.com", pw)
	outTok := e.login("out@example.com", pw)

	// Create team for ratings tests
	code, tmResp, _ := e.req("POST", "/api/v1/admin/teams", adminTok, map[string]any{
		"name": "فريق الجودة", "name_en": "Quality Team", "lead_id": leadID,
	})
	if code != 201 {
		t.Fatalf("create team failed: %d", code)
	}
	var tm map[string]any
	_ = json.Unmarshal(tmResp.Data, &tm)
	teamID := int64(tm["id"].(float64))

	// Create active project
	code, pResp, raw := e.req("POST", "/api/v1/projects", ceoTok, map[string]any{
		"name": "Closing Project", "description": "Testing done notes & PDFs", "pm_id": pmID,
		"start": "2026-01-01", "end": "2026-12-31", "member_ids": []int64{empID},
	})
	if code != 201 {
		t.Fatalf("create project failed (%d): %s", code, string(raw))
	}
	var proj map[string]any
	_ = json.Unmarshal(pResp.Data, &proj)
	pid := int64(proj["id"].(float64))

	// Part 1: Closing notes & PDFs on completed project
	// Active project -> monitor gets 409 BAD_STATE; pm gets 403
	code, activeNoteErr, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/notes", pid), monTok, map[string]any{"body": "Too early"})
	if code != 409 || activeNoteErr.Code != "BAD_STATE" {
		t.Fatalf("expected 409 BAD_STATE on active project note, got code=%d err=%q", code, activeNoteErr.Code)
	}
	code, _, _ = e.req("POST", fmt.Sprintf("/api/v1/projects/%d/notes", pid), pmTok, map[string]any{"body": "PM cannot"})
	if code != 403 {
		t.Fatalf("expected 403 for PM adding closing note, got %d", code)
	}

	// End project -> done
	code, _, raw = e.req("POST", fmt.Sprintf("/api/v1/projects/%d/end", pid), monTok, map[string]any{"note": "Ready to close"})
	if code != 200 {
		t.Fatalf("end project failed (%d): %s", code, string(raw))
	}

	// Monitor and CEO can still upload PDF attachments to the done project!
	for _, who := range []struct {
		name string
		tok  string
	}{{"monitor", monTok}, {"ceo", ceoTok}} {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", who.name+"-closing.pdf")
		_, _ = fw.Write([]byte("%PDF-1.4\nclosing doc"))
		_ = mw.Close()
		req, _ := http.NewRequest("POST", fmt.Sprintf("%s/api/v1/projects/%d/attachments", e.srv.URL, pid), &buf)
		req.Header.Set("Authorization", "Bearer "+who.tok)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != 201 {
			t.Fatalf("expected %s to upload PDF to done project (201), got err=%v res=%v", who.name, err, res)
		}
		res.Body.Close()
	}

	// Body validation (empty / > 2000 runes -> 422 on body)
	for _, badBody := range []string{"   ", strings.Repeat("n", 2001)} {
		code, bErr, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/notes", pid), monTok, map[string]any{"body": badBody})
		if code != 422 || bErr.Errors["body"] == nil {
			t.Fatalf("expected 422 on body, got code=%d errs=%v", code, bErr.Errors)
		}
	}

	// Monitor adds note 1 & note 2; CEO adds note 3
	code, n1Resp, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/notes", pid), monTok, map[string]any{"body": "  First closing note  "})
	if code != 201 {
		t.Fatalf("POST note 1 failed: %d", code)
	}
	var n1 map[string]any
	_ = json.Unmarshal(n1Resp.Data, &n1)
	n1ID := int64(n1["id"].(float64))
	if n1["body"] != "First closing note" || int64(n1["author_id"].(float64)) != monID {
		t.Fatalf("unexpected note 1 shape: %v", n1)
	}
	_, n2Resp, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/notes", pid), monTok, map[string]any{"body": "Second closing note"})
	var n2 map[string]any
	_ = json.Unmarshal(n2Resp.Data, &n2)
	n2ID := int64(n2["id"].(float64))
	_, n3Resp, _ := e.req("POST", fmt.Sprintf("/api/v1/projects/%d/notes", pid), ceoTok, map[string]any{"body": "CEO closing note"})
	var n3 map[string]any
	_ = json.Unmarshal(n3Resp.Data, &n3)
	n3ID := int64(n3["id"].(float64))

	// GET notes: oldest first for members; outsider -> 404
	code, _, _ = e.req("GET", fmt.Sprintf("/api/v1/projects/%d/notes", pid), outTok, nil)
	if code != 404 {
		t.Fatalf("expected 404 notes for outsider, got %d", code)
	}
	code, notesResp, _ := e.req("GET", fmt.Sprintf("/api/v1/projects/%d/notes", pid), empTok, nil)
	var notesList []map[string]any
	_ = json.Unmarshal(notesResp.Data, &notesList)
	if code != 200 || len(notesList) != 3 || int64(notesList[0]["id"].(float64)) != n1ID || int64(notesList[2]["id"].(float64)) != n3ID {
		t.Fatalf("expected 3 notes oldest-first, got %v", notesList)
	}

	// Delete permissions: emp -> 403; outsider -> 404; monitor cannot delete CEO's note -> 403; monitor deletes own note -> 200; CEO deletes monitor's remaining note -> 200
	code, _, _ = e.req("DELETE", fmt.Sprintf("/api/v1/project-notes/%d", n1ID), empTok, nil)
	if code != 403 {
		t.Fatalf("expected 403 deleting closing note as emp, got %d", code)
	}
	code, _, _ = e.req("DELETE", fmt.Sprintf("/api/v1/project-notes/%d", n1ID), outTok, nil)
	if code != 404 {
		t.Fatalf("expected 404 deleting closing note as outsider, got %d", code)
	}
	code, _, _ = e.req("DELETE", fmt.Sprintf("/api/v1/project-notes/%d", n3ID), monTok, nil)
	if code != 403 {
		t.Fatalf("expected 403 deleting CEO note as monitor, got %d", code)
	}
	code, _, _ = e.req("DELETE", fmt.Sprintf("/api/v1/project-notes/%d", n1ID), monTok, nil)
	if code != 200 {
		t.Fatalf("expected 200 deleting own note as monitor, got %d", code)
	}
	code, _, _ = e.req("DELETE", fmt.Sprintf("/api/v1/project-notes/%d", n2ID), ceoTok, nil)
	if code != 200 {
		t.Fatalf("expected 200 deleting monitor note as CEO, got %d", code)
	}

	// Part 2: Quick ratings with factors + summary + rating_given
	// Invalid factors -> 422 on "factors"
	badFactorPayloads := []any{
		[]any{},
		[]any{
			map[string]any{"type": "quality", "score": 5},
			map[string]any{"type": "deadlines", "score": 4},
			map[string]any{"type": "teamwork", "score": 4},
			map[string]any{"type": "attitude", "score": 4},
			map[string]any{"type": "incident", "score": 4},
			map[string]any{"type": "other", "score": 4},
			map[string]any{"type": "quality", "score": 4},
		},
		[]any{map[string]any{"type": "quality", "score": 5}, map[string]any{"type": "quality", "score": 3}},
		[]any{map[string]any{"type": "bogus", "score": 5}},
		[]any{map[string]any{"type": "quality", "score": 3.5}},
		[]any{map[string]any{"type": "quality", "score": 6}},
	}
	for _, bf := range badFactorPayloads {
		code, rErr, _ := e.req("POST", fmt.Sprintf("/api/v1/teams/%d/ratings", teamID), monTok, map[string]any{
			"factors": bf, "reason": "Test validation",
		})
		if code != 422 || rErr.Errors["factors"] == nil {
			t.Fatalf("expected 422 on factors for %v, got code=%d errs=%v", bf, code, rErr.Errors)
		}
	}

	// Legacy rating without factors omits "factors"
	code, legResp, raw := e.req("POST", fmt.Sprintf("/api/v1/teams/%d/ratings", teamID), ceoTok, map[string]any{
		"score": 4, "reason_type": "teamwork", "reason": "Legacy path",
	})
	if code != 201 {
		t.Fatalf("legacy rating failed (%d): %s", code, string(raw))
	}
	var legMap map[string]any
	_ = json.Unmarshal(legResp.Data, &legMap)
	if _, hasF := legMap["factors"]; hasF {
		t.Fatalf("expected legacy rating without factors to omit 'factors', got %v", legMap["factors"])
	}

	// Monitor creates private team rating with factors (5, 4 -> avg 4.5 -> rounded 5, first type quality), omitting standalone score/reason_type!
	code, fResp, raw := e.req("POST", fmt.Sprintf("/api/v1/teams/%d/ratings", teamID), monTok, map[string]any{
		"factors": []map[string]any{
			{"type": "quality", "score": 5},
			{"type": "deadlines", "score": 4},
		},
		"reason":  "Great delivery despite tight schedule",
		"private": true,
	})
	if code != 201 {
		t.Fatalf("multi-factor team rating failed (%d): %s", code, string(raw))
	}
	var fRating map[string]any
	_ = json.Unmarshal(fRatingBytes(fResp.Data), &fRating)
	if int(fRating["score"].(float64)) != 5 || fRating["reason_type"] != "quality" || len(fRating["factors"].([]any)) != 2 {
		t.Fatalf("unexpected computed score/reason_type/factors: %v", fRating)
	}
	rID := int64(fRating["id"].(float64))

	// Check CEO notifications: rating_given sent for monitor's PRIVATE rating with team_id, factors="quality:5,deadlines:4", team_name/team_name_en!
	_, ceoNotifsResp, _ := e.req("GET", "/api/v1/notifications", ceoTok, nil)
	var ceoNotifs []map[string]any
	_ = json.Unmarshal(ceoNotifsResp.Data, &ceoNotifs)
	var gotTeamNotif map[string]any
	for _, n := range ceoNotifs {
		if n["kind"] == "rating_given" {
			gotTeamNotif = n
			break
		}
	}
	if gotTeamNotif == nil || gotTeamNotif["team_id"] == nil || int64(gotTeamNotif["team_id"].(float64)) != teamID {
		t.Fatalf("expected rating_given notification with team_id=%d, got %v", teamID, ceoNotifs)
	}
	ntData := gotTeamNotif["data"].(map[string]any)
	if ntData["score"] != "5" || ntData["factors"] != "quality:5,deadlines:4" || ntData["team_name"] != "فريق الجودة" || ntData["team_name_en"] != "Quality Team" {
		t.Fatalf("unexpected team rating_given notification data: %v", ntData)
	}

	// Summary by_type counts each factor once (quality=1, deadlines=1, teamwork=1 from legacy)
	_, sumResp, _ := e.req("GET", "/api/v1/teams/ratings/summary", ceoTok, nil)
	var sums []map[string]any
	_ = json.Unmarshal(sumResp.Data, &sums)
	byType := sums[0]["ratings"].(map[string]any)["by_type"].(map[string]any)
	if int(byType["quality"].(float64)) != 1 || int(byType["deadlines"].(float64)) != 1 || int(byType["teamwork"].(float64)) != 1 {
		t.Fatalf("expected by_type quality=1 deadlines=1 teamwork=1, got %v", byType)
	}

	// Monitor creates person rating with factors -> CEO gets rating_given with person_id, person_name, factors
	code, prResp, raw := e.req("POST", fmt.Sprintf("/api/v1/people/%d/ratings", empID), monTok, map[string]any{
		"factors": []map[string]any{
			{"type": "attitude", "score": 3},
			{"type": "incident", "score": 5},
		},
		"reason": "Handled incident calmly",
	})
	if code != 201 {
		t.Fatalf("person multi-factor rating failed (%d): %s", code, string(raw))
	}
	var prObj map[string]any
	_ = json.Unmarshal(prResp.Data, &prObj)
	if int(prObj["score"].(float64)) != 4 || prObj["reason_type"] != "attitude" {
		t.Fatalf("expected person rating score=4 reason_type=attitude, got %v", prObj)
	}

	_, ceoNotifs2Resp, _ := e.req("GET", "/api/v1/notifications", ceoTok, nil)
	var ceoNotifs2 []map[string]any
	_ = json.Unmarshal(ceoNotifs2Resp.Data, &ceoNotifs2)
	var gotPersonNotif map[string]any
	for _, n := range ceoNotifs2 {
		if n["kind"] == "rating_given" && n["team_id"] == nil {
			gotPersonNotif = n
			break
		}
	}
	if gotPersonNotif == nil {
		t.Fatalf("expected person rating_given notification for CEO, got %v", ceoNotifs2)
	}
	npData := gotPersonNotif["data"].(map[string]any)
	if int64(npData["person_id"].(float64)) != empID || npData["person_name"] != "Emp" || npData["factors"] != "attitude:3,incident:5" {
		t.Fatalf("unexpected person rating_given data: %v", npData)
	}

	// PATCH rating updates factors, score, reason_type cleanly and does NOT emit another rating_given
	code, updResp, raw := e.req("PATCH", fmt.Sprintf("/api/v1/ratings/%d", rID), monTok, map[string]any{
		"factors": []map[string]any{
			{"type": "teamwork", "score": 2},
			{"type": "quality", "score": 2},
		},
		"reason":  "Updated factors",
		"private": true,
	})
	if code != 200 {
		t.Fatalf("PATCH rating failed (%d): %s", code, string(raw))
	}
	var updObj map[string]any
	_ = json.Unmarshal(updResp.Data, &updObj)
	if int(updObj["score"].(float64)) != 2 || updObj["reason_type"] != "teamwork" || len(updObj["factors"].([]any)) != 2 {
		t.Fatalf("unexpected updated rating shape: %v", updObj)
	}

	// CEO turns off rating_given preference -> accepted 200, and subsequent rating skips notification
	code, prefResp, raw := e.req("PUT", "/api/v1/notifications/preferences", ceoTok, map[string]any{"rating_given": false})
	if code != 200 {
		t.Fatalf("PUT notifications/preferences rating_given=false failed (%d): %s", code, string(raw))
	}
	var prefs map[string]bool
	_ = json.Unmarshal(prefResp.Data, &prefs)
	if prefs["rating_given"] != false {
		t.Fatalf("expected rating_given=false saved, got %v", prefs)
	}

	var beforeCnt int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE kind = 'rating_given'`).Scan(&beforeCnt)
	_, _, _ = e.req("POST", fmt.Sprintf("/api/v1/people/%d/ratings", empID), monTok, map[string]any{
		"score": 5, "reason_type": "other", "reason": "Should respect CEO opt-out",
	})
	var afterCnt int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE kind = 'rating_given'`).Scan(&afterCnt)
	if afterCnt != beforeCnt {
		t.Fatalf("expected rating_given preference=false to suppress notification, before=%d after=%d", beforeCnt, afterCnt)
	}
}

func TestTrialTeamExistingEmployees(t *testing.T) {
	pw := "Password#1234"
	e := newTestEnv(t)

	ceoID := e.seedUser("CEO", "ceo@example.com", "ceo", pw, nil, nil)
	adminID := e.seedUser("Admin", "admin@example.com", "admin", pw, nil, nil)
	monID := e.seedUser("Monitor", "mon@example.com", "monitor", pw, nil, nil)
	empID := e.seedUser("سارة علي", "sara@example.com", "employee", pw, nil, nil)
	inactID := e.seedUser("Inactive", "off@example.com", "employee", pw, nil, nil)

	_, _ = e.db.Exec(`UPDATE users SET title = 'Senior QA', phone = '+9647700001122' WHERE id = ?`, empID)
	_, _ = e.db.Exec(`UPDATE users SET active = 0 WHERE id = ?`, inactID)

	monTok := e.login("mon@example.com", pw)
	empTok := e.login("sara@example.com", pw)

	code, tResp, raw := e.req("POST", "/api/v1/trials", monTok, map[string]any{
		"name": "QA Candidates", "started_on": "2026-11-01",
	})
	if code != 201 {
		t.Fatalf("create trial team failed (%d): %s", code, string(raw))
	}
	var team map[string]any
	_ = json.Unmarshal(tResp.Data, &team)
	tid := int64(team["id"].(float64))

	// Invalid user_id candidates -> 422 on user_id (ceo, admin, self, inactive, missing)
	for _, badUID := range []int64{ceoID, adminID, monID, inactID, 999999} {
		code, uErr, _ := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/members", tid), monTok, map[string]any{"user_id": badUID})
		if code != 422 || uErr.Errors["user_id"] == nil {
			t.Fatalf("expected 422 on user_id for %d, got code=%d errs=%v", badUID, code, uErr.Errors)
		}
	}

	// Add existing employee -> copies account fields, ignores body text, returns user_id
	code, mResp, raw := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/members", tid), monTok, map[string]any{
		"user_id":   empID,
		"name":      "Ignored Name",
		"specialty": "Ignored Specialty",
		"phone":     "000",
		"email":     "ignored@example.com",
		"joined_on": "2026-11-01",
	})
	if code != 201 {
		t.Fatalf("add existing employee failed (%d): %s", code, string(raw))
	}
	var mObj map[string]any
	_ = json.Unmarshal(mResp.Data, &mObj)
	if int64(mObj["user_id"].(float64)) != empID || mObj["name"] != "سارة علي" || mObj["specialty"] != "Senior QA" ||
		mObj["phone"] != "+9647700001122" || mObj["email"] != "sara@example.com" || mObj["joined_on"] != "2026-11-01" {
		t.Fatalf("unexpected linked trial member object: %v", mObj)
	}

	// Duplicate employee on same trial team -> 422 on user_id
	code, dupErr, _ := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/members", tid), monTok, map[string]any{"user_id": empID})
	if code != 422 || dupErr.Errors["user_id"] == nil {
		t.Fatalf("expected 422 on duplicate user_id, got code=%d errs=%v", code, dupErr.Errors)
	}

	// New person without user_id still works & omits user_id
	code, newResp, raw := e.req("POST", fmt.Sprintf("/api/v1/trials/%d/members", tid), monTok, map[string]any{
		"name": "External Candidate", "specialty": "UI/UX", "email": "EXT@EXAMPLE.COM",
	})
	if code != 201 {
		t.Fatalf("add external trial member failed (%d): %s", code, string(raw))
	}
	var newObj map[string]any
	_ = json.Unmarshal(newResp.Data, &newObj)
	if _, hasUID := newObj["user_id"]; hasUID || newObj["email"] != "ext@example.com" {
		t.Fatalf("unexpected external trial member object: %v", newObj)
	}

	// Detail GET returns both members with/without user_id accurately
	code, detResp, _ := e.req("GET", fmt.Sprintf("/api/v1/trials/%d", tid), monTok, nil)
	if code != 200 {
		t.Fatalf("GET trial detail failed: %d", code)
	}
	var det map[string]any
	_ = json.Unmarshal(detResp.Data, &det)
	mems := det["members"].([]any)
	if len(mems) != 2 || int64(mems[0].(map[string]any)["user_id"].(float64)) != empID || mems[1].(map[string]any)["user_id"] != nil {
		t.Fatalf("unexpected trial detail members: %v", mems)
	}

	// Employee received 0 notifications and still cannot see trials (403)
	var notifCnt int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ?`, empID).Scan(&notifCnt)
	if notifCnt != 0 {
		t.Fatalf("expected 0 notifications for trial-linked employee, got %d", notifCnt)
	}
	code, _, _ = e.req("GET", "/api/v1/trials", empTok, nil)
	if code != 403 {
		t.Fatalf("expected 403 for employee accessing /trials, got %d", code)
	}
}

func fRatingBytes(b json.RawMessage) []byte { return b }
