package resources_test

import (
	"encoding/json"
	"net/http"
	"regexp"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/hypervisor-io/terraform-provider-iaas/internal/acctest"
)

// ---------------------------------------------------------------------------
// iaas_desktop (Virtual Desktop, Beta, task 356) - MOCK-backed lifecycle proofs.
//
// The desktop GET returns the FULL envelope {success, company_code, available,
// can_manage, account_left, users, desktop}; desktop is null when the server
// has no desktop. Enable/retry/set-user are asynchronous (poll until busy
// clears and state is ready; attention is terminal). The one-time generated
// password is returned exactly once (enable with user="new", the password
// endpoint, set-user with "new") and lives in the sensitive password attribute.
//
// The IAAS_DESKTOP_POLL_INTERVAL seam is set tiny so waiters never sleep.
// ---------------------------------------------------------------------------

const (
	desktopInstanceID = "11111111-1111-1111-1111-111111111111"
	desktopPath       = "/instance/" + desktopInstanceID + "/desktop"
	desktopUserID1    = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaa1"
	desktopUserID2    = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaa2"
)

// desktopMock is the stateful server-side desktop of one instance.
type desktopMock struct {
	exists      atomic.Bool // the desktop row exists (GET desktop != null)
	state       atomic.Value
	busy        atomic.Bool
	notice      atomic.Value
	needsReset  atomic.Bool
	mode        atomic.Value
	clipboard   atomic.Value
	winUsername atomic.Value
	winDomain   atomic.Value
	admin       atomic.Bool
	userID      atomic.Value
	username    atomic.Value
	displayName atomic.Value
	sessionOn   atomic.Bool

	// preparePolls, when > 0, makes the next N GETs answer preparing+busy so a
	// test can watch the waiter poll before it converges.
	preparePolls atomic.Int32
}

func newDesktopMock() *desktopMock {
	m := &desktopMock{}
	m.state.Store("ready")
	m.notice.Store("")
	m.mode.Store("managed")
	m.clipboard.Store("off")
	m.winUsername.Store("")
	m.winDomain.Store("")
	m.userID.Store("")
	m.username.Store("")
	m.displayName.Store("")
	return m
}

// envelope builds the desktop GET answer.
func (m *desktopMock) envelope() map[string]any {
	env := map[string]any{
		"success":      true,
		"company_code": "abcde-fghij",
		"available":    true,
		"can_manage":   true,
		"account_left": nil,
		"users":        []any{},
		"desktop":      nil,
	}
	if !m.exists.Load() {
		return env
	}
	notice := m.notice.Load().(string)
	var noticeVal any
	if notice != "" {
		noticeVal = notice
	}
	desk := map[string]any{
		"state":            m.state.Load().(string),
		"reachable":        true,
		"notice":           noticeVal,
		"busy":             m.busy.Load(),
		"mode":             m.mode.Load().(string),
		"windows_username": nilOrString(m.winUsername.Load().(string)),
		"windows_domain":   m.winDomain.Load().(string),
		"admin":            m.admin.Load(),
		"clipboard":        m.clipboard.Load().(string),
		"needs_reset":      m.needsReset.Load(),
		"user":             nil,
		"session":          nil,
		"firewall":         nil,
	}
	if uid := m.userID.Load().(string); uid != "" {
		desk["user"] = map[string]any{
			"id":           uid,
			"username":     m.username.Load().(string),
			"display_name": nilOrString(m.displayName.Load().(string)),
			"totp":         false,
			"can_edit":     true,
		}
	}
	if m.sessionOn.Load() {
		desk["session"] = map[string]any{
			"client":  "app",
			"address": "203.0.113.9",
			"since":   "2026-12-26T10:00:00+00:00",
		}
	}
	env["desktop"] = desk
	return env
}

func nilOrString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// register wires the desktop endpoints onto the mock server.
func (m *desktopMock) register(t *testing.T, srv *acctest.MockServer, enablePassword string) {
	t.Helper()

	// GET - the full envelope; while preparePolls > 0 answer preparing+busy and
	// count the poll down (so a test can prove the waiter really polled).
	srv.Handle("GET", desktopPath, func(w http.ResponseWriter, r *http.Request) {
		if n := m.preparePolls.Load(); n > 0 {
			m.preparePolls.Add(-1)
			m.busy.Store(true)
			m.state.Store("preparing")
		} else if m.exists.Load() && m.state.Load().(string) == "preparing" {
			m.busy.Store(false)
			m.state.Store("ready")
		}
		writeJSON(w, http.StatusOK, m.envelope())
	})

	// POST enable - records the row; returns the one-time password only when the
	// body asks for a new desktop user.
	srv.Handle("POST", desktopPath, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)

		mode, _ := body["mode"].(string)
		m.exists.Store(true)
		m.mode.Store(mode)
		m.state.Store("ready")
		m.busy.Store(false)
		m.notice.Store("")
		m.needsReset.Store(false)
		if wu, ok := body["windows_username"].(string); ok {
			m.winUsername.Store(wu)
		}
		if wd, ok := body["windows_domain"].(string); ok {
			m.winDomain.Store(wd)
		}
		if ad, ok := body["admin"].(bool); ok {
			m.admin.Store(ad)
		}
		user, _ := body["user"].(string)
		resp := map[string]any{"success": true}
		switch user {
		case "new":
			if un, ok := body["username"].(string); ok {
				m.username.Store(un)
				m.userID.Store(desktopUserID1)
			}
			if dn, ok := body["display_name"].(string); ok {
				m.displayName.Store(dn)
			}
			if enablePassword != "" {
				resp["password"] = enablePassword
			}
		case "keep":
			// re-entry of existing Windows credentials: the assigned user stays.
		default:
			m.userID.Store(user)
			m.username.Store("assigned-user")
		}
		writeJSON(w, http.StatusOK, resp)
	})

	// PUT settings - synchronous, 204, no body.
	srv.Handle("PUT", desktopPath, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if cb, ok := body["clipboard"].(string); ok {
			m.clipboard.Store(cb)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	// DELETE disable - the row is gone immediately; 204.
	srv.Handle("DELETE", desktopPath, func(w http.ResponseWriter, r *http.Request) {
		if !m.exists.Load() {
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "This server has no desktop.", "reason": "not_found"})
			return
		}
		m.exists.Store(false)
		m.sessionOn.Store(false)
		w.WriteHeader(http.StatusNoContent)
	})

	// POST retry - queues another setup (the next GETs answer preparing when a
	// poll proof is wanted); 204.
	srv.Handle("POST", desktopPath+"/retry", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if reset, _ := body["reset"].(bool); reset && m.needsReset.Load() {
			m.needsReset.Store(false)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	// DELETE session - 204.
	srv.Handle("DELETE", desktopPath+"/session", func(w http.ResponseWriter, r *http.Request) {
		m.sessionOn.Store(false)
		w.WriteHeader(http.StatusNoContent)
	})

	// POST password - one-time password, shown once; 200.
	srv.Handle("POST", desktopPath+"/password", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "password": "rotated-one-time-pw"})
	})

	// PUT user - the password rides along ONLY when user="new".
	srv.Handle("PUT", desktopPath+"/user", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		resp := map[string]any{"success": true}
		switch user, _ := body["user"].(string); user {
		case "new":
			if un, ok := body["username"].(string); ok {
				m.username.Store(un)
				m.userID.Store(desktopUserID2)
			}
			if dn, ok := body["display_name"].(string); ok {
				m.displayName.Store(dn)
			}
			resp["password"] = "setuser-one-time-pw"
		default:
			m.userID.Store(user)
			m.username.Store("assigned-user")
		}
		writeJSON(w, http.StatusOK, resp)
	})
}

// TestUnitDesktop_managedLifecycle drives the managed-mode lifecycle: enable
// with user="new" (one-time password lands in the sensitive attribute), poll
// preparing -> ready, import by the server id, clipboard update, the three
// action triggers (retry with reset, end session, reset password), and disable
// on destroy.
func TestUnitDesktop_managedLifecycle(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_DESKTOP_POLL_INTERVAL", "1ms")

	srv := acctest.NewMockServer(t)
	m := newDesktopMock()
	// The first two GETs after enable answer preparing+busy so the waiter
	// really polls before it converges.
	m.preparePolls.Store(2)
	m.register(t, srv, "enable-one-time-pw")

	providerCfg := acctest.ProviderConfig(srv.Endpoint())
	createCfg := providerCfg + `
resource "iaas_desktop" "test" {
  instance_id  = "` + desktopInstanceID + `"
  mode         = "managed"
  user         = "new"
  username     = "anna"
  display_name = "Anna"
}
`
	clipboardCfg := providerCfg + `
resource "iaas_desktop" "test" {
  instance_id  = "` + desktopInstanceID + `"
  mode         = "managed"
  user         = "new"
  username     = "anna"
  display_name = "Anna"
  clipboard    = "both"
}
`
	triggersCfg := providerCfg + `
resource "iaas_desktop" "test" {
  instance_id    = "` + desktopInstanceID + `"
  mode           = "managed"
  user           = "new"
  username       = "anna"
  display_name   = "Anna"
  clipboard      = "both"
  retry_setup    = "retry-1"
  retry_reset    = true
  end_session    = "end-1"
  reset_password = "pw-1"
}
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			// Enable managed with a new desktop user: the one-time password is
			// captured; the waiter polls preparing -> ready (2 prepared polls).
			{
				Config: createCfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_desktop.test", "id", desktopInstanceID),
					resource.TestCheckResourceAttr("iaas_desktop.test", "instance_id", desktopInstanceID),
					resource.TestCheckResourceAttr("iaas_desktop.test", "state", "ready"),
					resource.TestCheckResourceAttr("iaas_desktop.test", "busy", "false"),
					resource.TestCheckResourceAttr("iaas_desktop.test", "mode", "managed"),
					resource.TestCheckResourceAttr("iaas_desktop.test", "password", "enable-one-time-pw"),
					resource.TestCheckResourceAttr("iaas_desktop.test", "user_id", desktopUserID1),
					resource.TestCheckResourceAttr("iaas_desktop.test", "user_username", "anna"),
					resource.TestCheckResourceAttr("iaas_desktop.test", "user_display_name", "Anna"),
					resource.TestCheckResourceAttr("iaas_desktop.test", "clipboard", "off"),
				),
			},
			// Import by the server id; write-only fields and the one-time
			// password cannot be read back.
			{
				ResourceName:            "iaas_desktop.test",
				ImportState:             true,
				ImportStateId:           desktopInstanceID,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"timeouts", "user", "username", "display_name", "windows_password", "retry_setup", "retry_reset", "end_session", "reset_password", "password"},
			},
			// Clipboard update - the synchronous settings PUT.
			{
				Config: clipboardCfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_desktop.test", "clipboard", "both"),
					// The password survives the update verbatim (no new one was
					// generated).
					resource.TestCheckResourceAttr("iaas_desktop.test", "password", "enable-one-time-pw"),
				),
			},
			// Action triggers: retry (with reset), end session, reset password.
			{
				Config: triggersCfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_desktop.test", "state", "ready"),
					// The reset_password trigger captured the new one-time password.
					resource.TestCheckResourceAttr("iaas_desktop.test", "password", "rotated-one-time-pw"),
					resource.TestCheckNoResourceAttr("iaas_desktop.test", "session_client"),
				),
			},
			// Destroy disables (DELETE) and the waiter confirms the desktop is gone.
		},
	})

	// The enable POST body carried the contract fields.
	var enableBody map[string]any
	if err := json.Unmarshal([]byte(lastPlainEnable(t, srv)), &enableBody); err != nil {
		t.Fatalf("enable body is not JSON: %v", err)
	}
	if enableBody["mode"] != "managed" || enableBody["user"] != "new" || enableBody["username"] != "anna" || enableBody["display_name"] != "Anna" {
		t.Errorf("enable body = %v", enableBody)
	}
	// The retry trigger sent reset:true, the session DELETE happened, and the
	// settings PUT carried clipboard.
	retries := srv.Requests("POST", desktopPath+"/retry")
	if len(retries) != 1 {
		t.Fatalf("expected 1 retry POST, got %d", len(retries))
	}
	var retryBody map[string]any
	_ = json.Unmarshal(retries[0].Body, &retryBody)
	if retryBody["reset"] != true {
		t.Errorf("retry body = %v; want reset:true", retryBody)
	}
	if sessions := srv.Requests("DELETE", desktopPath+"/session"); len(sessions) != 1 {
		t.Errorf("expected 1 session DELETE, got %d", len(sessions))
	}
	puts := srv.Requests("PUT", desktopPath)
	if len(puts) != 1 {
		t.Fatalf("expected 1 settings PUT, got %d", len(puts))
	}
	var putBody map[string]any
	_ = json.Unmarshal(puts[0].Body, &putBody)
	if putBody["clipboard"] != "both" {
		t.Errorf("settings body = %v", putBody)
	}
	if passwords := srv.Requests("POST", desktopPath+"/password"); len(passwords) != 1 {
		t.Errorf("expected 1 password POST, got %d", len(passwords))
	}
	if dels := srv.Requests("DELETE", desktopPath); len(dels) != 1 {
		t.Errorf("expected 1 disable DELETE, got %d", len(dels))
	}
	if gets := srv.Requests("GET", desktopPath); len(gets) < 3 {
		t.Errorf("expected the create waiter to poll (>=3 GETs incl. 2 preparing), got %d", len(gets))
	}
}

// lastPlainEnable returns the body of the enable POST (the mock overwrites a
// shared slot with retry/set-user bodies, so read the recorded requests).
func lastPlainEnable(t *testing.T, srv *acctest.MockServer) string {
	t.Helper()
	posts := srv.Requests("POST", desktopPath)
	if len(posts) == 0 {
		t.Fatal("expected an enable POST")
	}
	return string(posts[0].Body)
}

// TestUnitDesktop_existingModeAndReentry drives existing-mode: enable with the
// Windows credentials and an existing desktop user, then re-enter the
// credentials by changing windows_password (the update must re-POST the enable
// with user="keep" and no password is generated).
func TestUnitDesktop_existingModeAndReentry(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_DESKTOP_POLL_INTERVAL", "1ms")

	srv := acctest.NewMockServer(t)
	m := newDesktopMock()
	m.register(t, srv, "")

	providerCfg := acctest.ProviderConfig(srv.Endpoint())
	createCfg := providerCfg + `
resource "iaas_desktop" "test" {
  instance_id      = "` + desktopInstanceID + `"
  mode             = "existing"
  user             = "` + desktopUserID1 + `"
  windows_username = "anna-pc"
  windows_password = "first-secret"
}
`
	reenterCfg := providerCfg + `
resource "iaas_desktop" "test" {
  instance_id      = "` + desktopInstanceID + `"
  mode             = "existing"
  user             = "` + desktopUserID1 + `"
  windows_username = "anna-pc"
  windows_password = "second-secret"
}
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config: createCfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_desktop.test", "state", "ready"),
					resource.TestCheckResourceAttr("iaas_desktop.test", "mode", "existing"),
					resource.TestCheckResourceAttr("iaas_desktop.test", "windows_username", "anna-pc"),
					resource.TestCheckResourceAttr("iaas_desktop.test", "user_id", desktopUserID1),
					// No password is generated for an existing user.
					resource.TestCheckNoResourceAttr("iaas_desktop.test", "password"),
				),
			},
			{
				Config: reenterCfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_desktop.test", "state", "ready"),
					resource.TestCheckNoResourceAttr("iaas_desktop.test", "password"),
				),
			},
		},
	})

	posts := srv.Requests("POST", desktopPath)
	if len(posts) != 2 {
		t.Fatalf("expected 2 enable POSTs (create + re-entry), got %d", len(posts))
	}
	var reentry map[string]any
	_ = json.Unmarshal(posts[1].Body, &reentry)
	if reentry["user"] != "keep" {
		t.Errorf("re-entry body user = %v; want \"keep\"", reentry["user"])
	}
	if reentry["windows_password"] != "second-secret" || reentry["windows_username"] != "anna-pc" {
		t.Errorf("re-entry body = %v", reentry)
	}
	if _, ok := reentry["mode"]; !ok || reentry["mode"] != "existing" {
		t.Errorf("re-entry body mode = %v; want existing", reentry["mode"])
	}
}

// TestUnitDesktop_setUser drives the set-user PUT: giving the desktop to a NEW
// user returns a one-time password (captured); giving it to another EXISTING
// user returns none (the previous password is preserved).
func TestUnitDesktop_setUser(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_DESKTOP_POLL_INTERVAL", "1ms")

	srv := acctest.NewMockServer(t)
	m := newDesktopMock()
	m.register(t, srv, "")

	providerCfg := acctest.ProviderConfig(srv.Endpoint())
	createCfg := providerCfg + `
resource "iaas_desktop" "test" {
  instance_id      = "` + desktopInstanceID + `"
  mode             = "existing"
  user             = "` + desktopUserID1 + `"
  windows_username = "anna-pc"
  windows_password = "first-secret"
}
`
	newUserCfg := providerCfg + `
resource "iaas_desktop" "test" {
  instance_id      = "` + desktopInstanceID + `"
  mode             = "existing"
  user             = "new"
  username         = "bob"
  display_name     = "Bob"
  windows_username = "anna-pc"
  windows_password = "first-secret"
}
`
	existingUserCfg := providerCfg + `
resource "iaas_desktop" "test" {
  instance_id      = "` + desktopInstanceID + `"
  mode             = "existing"
  user             = "` + desktopUserID2 + `"
  windows_username = "anna-pc"
  windows_password = "first-secret"
}
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: createCfg},
			{
				Config: newUserCfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("iaas_desktop.test", "password", "setuser-one-time-pw"),
					resource.TestCheckResourceAttr("iaas_desktop.test", "user_username", "bob"),
				),
			},
			{
				Config: existingUserCfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					// No new password: the previous one is preserved verbatim.
					resource.TestCheckResourceAttr("iaas_desktop.test", "password", "setuser-one-time-pw"),
					resource.TestCheckResourceAttr("iaas_desktop.test", "user_id", desktopUserID2),
				),
			},
		},
	})

	setusers := srv.Requests("PUT", desktopPath+"/user")
	if len(setusers) != 2 {
		t.Fatalf("expected 2 set-user PUTs, got %d", len(setusers))
	}
	var b1 map[string]any
	_ = json.Unmarshal(setusers[0].Body, &b1)
	if b1["user"] != "new" || b1["username"] != "bob" || b1["display_name"] != "Bob" {
		t.Errorf("set-user body 1 = %v", b1)
	}
	var b2 map[string]any
	_ = json.Unmarshal(setusers[1].Body, &b2)
	if b2["user"] != desktopUserID2 {
		t.Errorf("set-user body 2 = %v; want user %s", b2, desktopUserID2)
	}
	if _, ok := b2["username"]; ok {
		t.Errorf("set-user body 2 must not carry username: %v", b2)
	}
}

// TestUnitDesktop_retryWithoutReset proves the retry trigger without
// retry_reset sends reset:false (the contract body is {reset}).
func TestUnitDesktop_retryWithoutReset(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_DESKTOP_POLL_INTERVAL", "1ms")

	srv := acctest.NewMockServer(t)
	m := newDesktopMock()
	m.register(t, srv, "")

	providerCfg := acctest.ProviderConfig(srv.Endpoint())
	createCfg := providerCfg + `
resource "iaas_desktop" "test" {
  instance_id = "` + desktopInstanceID + `"
  mode        = "managed"
  user        = "new"
  username    = "anna"
}
`
	retryCfg := providerCfg + `
resource "iaas_desktop" "test" {
  instance_id = "` + desktopInstanceID + `"
  mode        = "managed"
  user        = "new"
  username    = "anna"
  retry_setup = "retry-plain"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: createCfg},
			{
				Config: retryCfg,
				Check:  resource.TestCheckResourceAttr("iaas_desktop.test", "state", "ready"),
			},
		},
	})

	retries := srv.Requests("POST", desktopPath+"/retry")
	if len(retries) != 1 {
		t.Fatalf("expected 1 retry POST, got %d", len(retries))
	}
	var body map[string]any
	_ = json.Unmarshal(retries[0].Body, &body)
	if v, ok := body["reset"].(bool); !ok || v {
		t.Errorf("retry body = %v; want reset:false", body)
	}
}

// TestUnitDesktop_attentionIsTerminal proves the waiter treats state
// "attention" as a terminal failure carrying the platform's notice and the
// needs_reset hint.
func TestUnitDesktop_attentionIsTerminal(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_DESKTOP_POLL_INTERVAL", "1ms")

	srv := acctest.NewMockServer(t)
	m := newDesktopMock()
	m.register(t, srv, "")
	// The enable POST flips the desktop straight into attention.
	srv.Handle("POST", desktopPath, func(w http.ResponseWriter, r *http.Request) {
		m.exists.Store(true)
		m.mode.Store("managed")
		m.state.Store("attention")
		m.busy.Store(false)
		m.notice.Store("The Windows account could not be prepared.")
		m.needsReset.Store(true)
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
	})

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_desktop" "test" {
  instance_id = "` + desktopInstanceID + `"
  mode        = "managed"
  user        = "new"
  username    = "anna"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)needs attention.*retry with reset = true`),
			},
		},
	})
}

// TestUnitDesktop_typedRefusals proves the typed refusals surface with their
// reason: 409 not_allowed (already on) and 422 not_available (the server
// cannot have desktop access).
func TestUnitDesktop_typedRefusals(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_DESKTOP_POLL_INTERVAL", "1ms")

	cases := []struct {
		name     string
		status   int
		body     string
		expectRe string
	}{
		{
			name:     "already on",
			status:   http.StatusConflict,
			body:     `{"message":"Desktop access is already on.","reason":"not_allowed"}`,
			expectRe: "not_allowed",
		},
		{
			name:     "not available",
			status:   http.StatusUnprocessableEntity,
			body:     `{"message":"Desktop access is only available for Windows servers.","reason":"not_available"}`,
			expectRe: "not_available",
		},
		{
			name:     "invalid request",
			status:   http.StatusUnprocessableEntity,
			body:     `{"message":"The username has already been taken.","reason":"invalid_request","errors":{"username":["The username has already been taken."]}}`,
			expectRe: "invalid_request",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := acctest.NewMockServer(t)
			m := newDesktopMock()
			m.register(t, srv, "")
			// Replace the enable handler with the canned refusal.
			srv.Handle("POST", desktopPath, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})

			cfg := acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_desktop" "test" {
  instance_id = "` + desktopInstanceID + `"
  mode        = "managed"
  user        = "new"
  username    = "anna"
}
`
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: acctest.Factories,
				Steps: []resource.TestStep{
					{
						Config:      cfg,
						ExpectError: regexp.MustCompile(tc.expectRe),
					},
				},
			})
		})
	}
}

// TestUnitDesktop_keepRefusedAtCreate proves user="keep" is refused at plan
// time on a create (keep is only for re-entering credentials on an
// already-enabled existing desktop).
func TestUnitDesktop_keepRefusedAtCreate(t *testing.T) {
	ensureTFBinary(t)

	srv := acctest.NewMockServer(t)
	m := newDesktopMock()
	m.register(t, srv, "")

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_desktop" "test" {
  instance_id = "` + desktopInstanceID + `"
  mode        = "existing"
  user        = "keep"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config:      cfg,
				ExpectError: regexp.MustCompile(`user = "keep" is only for re-entering`),
			},
		},
	})
	if posts := srv.Requests("POST", desktopPath); len(posts) != 0 {
		t.Errorf("the plan-time refusal must not reach the API, got %d enable POSTs", len(posts))
	}
}

// TestUnitDesktop_managedFieldsRefusedInConfig proves the config validation:
// windows_* credentials are refused in managed mode.
func TestUnitDesktop_managedFieldsRefusedInConfig(t *testing.T) {
	ensureTFBinary(t)

	srv := acctest.NewMockServer(t)
	m := newDesktopMock()
	m.register(t, srv, "")

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_desktop" "test" {
  instance_id      = "` + desktopInstanceID + `"
  mode             = "managed"
  user             = "new"
  username         = "anna"
  windows_username = "anna-pc"
  windows_password = "secret"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{
				Config:      cfg,
				ExpectError: regexp.MustCompile(`only valid with mode = "existing"`),
			},
		},
	})
}

// TestUnitDesktop_driftDisableOutside proves Read removes the resource from
// state when the desktop was disabled outside the configuration (desktop null
// in the GET).
func TestUnitDesktop_driftDisableOutside(t *testing.T) {
	ensureTFBinary(t)
	t.Setenv("IAAS_DESKTOP_POLL_INTERVAL", "1ms")

	srv := acctest.NewMockServer(t)
	m := newDesktopMock()
	m.register(t, srv, "")

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_desktop" "test" {
  instance_id = "` + desktopInstanceID + `"
  mode        = "managed"
  user        = "new"
  username    = "anna"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				// Disable out of band, then refresh: the plan must want to
				// recreate (the resource left the state).
				PreConfig: func() { m.exists.Store(false) },
				Config:    cfg,
				// After the refresh dropped it from state, the apply
				// re-enables: the desktop exists again.
				Check: resource.TestCheckResourceAttr("iaas_desktop.test", "state", "ready"),
			},
		},
	})
	// Two enable POSTs: the create, then the re-enable after the out-of-band
	// disable dropped the resource from the state (the teardown destroy is a
	// DELETE, not a POST).
	if posts := srv.Requests("POST", desktopPath); len(posts) != 2 {
		t.Errorf("expected 2 enable POSTs (create + re-enable after drift), got %d", len(posts))
	}
	if dels := srv.Requests("DELETE", desktopPath); len(dels) < 1 {
		t.Errorf("expected the teardown disable DELETE, got %d", len(dels))
	}
}
