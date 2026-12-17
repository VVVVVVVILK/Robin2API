package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStoreLifecycleAndPersistence(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "secret-admin-pass")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if !s.VerifyAdminPassword("secret-admin-pass") {
		t.Fatal("VerifyAdminPassword failed for correct password")
	}
	if s.VerifyAdminPassword("wrong-pass") {
		t.Fatal("VerifyAdminPassword accepted wrong password")
	}

	keyRec, plain, err := s.CreateAPIKey("")
	if err != nil || keyRec.ID == "" || plain == "" {
		t.Fatalf("CreateAPIKey failed: %v", err)
	}
	if len(plain) < 4 || plain[:3] != "vk-" {
		t.Fatalf("expected vk- prefix, got %q", plain)
	}
	if keyRec.Name != "默认密钥" {
		t.Fatalf("expected default Chinese name 默认密钥, got %q", keyRec.Name)
	}
	if len(keyRec.CreatedAt) != 19 || keyRec.CreatedAt[10] != ' ' {
		t.Fatalf("expected local YYYY-MM-DD HH:mm:ss timestamp, got %q", keyRec.CreatedAt)
	}
	authed, ok := s.AuthenticateAPIKey(plain)
	if !ok || authed.ID != keyRec.ID {
		t.Fatalf("AuthenticateAPIKey failed: ok=%v, rec=%+v", ok, authed)
	}

	acc, err := s.UpsertAccount(&AccountRecord{
		Email:        "demo@example.com",
		Subject:      "sub_12345",
		Label:        "Demo Account",
		Enabled:      true,
		AccessToken:  "at_1",
		RefreshToken: "rt_1",
	})
	if err != nil || acc.ID == "" {
		t.Fatalf("UpsertAccount failed: %v", err)
	}

	// Re-open from disk and ensure persistence
	s2, err := Open(dir, "")
	if err != nil {
		t.Fatalf("Re-open failed: %v", err)
	}
	if _, ok := s2.AuthenticateAPIKey(plain); !ok {
		t.Fatal("API key did not persist across reload")
	}
	listed := s2.ListAPIKeys()
	if len(listed) != 1 || listed[0].Secret != plain {
		t.Fatalf("expected persisted key secret for local admin re-copy, got %+v", listed)
	}
	if err := s2.RevokeAPIKey(keyRec.ID); err != nil {
		t.Fatalf("RevokeAPIKey failed: %v", err)
	}
	if _, ok := s2.AuthenticateAPIKey(plain); ok {
		t.Fatal("revoked API key should be rejected")
	}
	views := s2.PublicAccounts()
	if len(views) != 1 || views[0].Email != "demo@example.com" {
		t.Fatalf("expected 1 persisted account, got %+v", views)
	}
}

func TestStoreLegacyStateBackwardCompatibility(t *testing.T) {
	dir := t.TempDir()
	// 模拟 v1.0.0 旧版 state.json（缺少 model_efforts、last_run_version、model_states、disabled_models）
	legacyJSON := `{
  "version": 1,
  "admin_password_salt": "abcd",
  "admin_password_hash": "efgh",
  "settings": {
    "host": "127.0.0.1",
    "port": 8787
  },
  "accounts": {
    "acc_old": {
      "id": "acc_old",
      "email": "pro-legacy@example.com",
      "subject": "sub_old",
      "label": "Old Pro",
      "enabled": true,
      "access_token": "at_old",
      "refresh_token": "rt_old",
      "subscription": {
        "source": "official",
        "rpc": "GetUserStatus",
        "status": "ok",
        "tier": "pro"
      }
    }
  },
  "api_keys": {
    "key_old": {
      "id": "key_old",
      "name": "旧密钥",
      "prefix": "vk-old",
      "hash": "hashval"
    }
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("write legacy state.json: %v", err)
	}
	s, err := Open(dir, "")
	if err != nil {
		t.Fatalf("Open legacy state failed: %v", err)
	}
	acc, ok := s.GetAccount("acc_old")
	if !ok {
		t.Fatal("legacy account must be preserved")
	}
	if acc.Subscription.Tier != "pro" || acc.Subscription.Status != "ok" {
		t.Fatalf("legacy Pro subscription must not be clobbered: %+v", acc.Subscription)
	}
	if acc.ModelStates == nil {
		t.Fatal("legacy account ModelStates must be initialized non-nil")
	}
	if len(s.ListAPIKeys()) != 1 {
		t.Fatalf("legacy api_keys must be preserved, got %d", len(s.ListAPIKeys()))
	}
	if err := s.SetLastRunVersion("1.2.1"); err != nil {
		t.Fatalf("SetLastRunVersion: %v", err)
	}
	if s.LastRunVersion() != "1.2.1" {
		t.Fatalf("expected LastRunVersion=1.2.1, got %q", s.LastRunVersion())
	}
}

func TestStoreOpenHealsLegacyRejectedModelStates(t *testing.T) {
	dir := t.TempDir()
	dirtyJSON := `{
  "version": 1,
  "admin_password_salt": "abcd",
  "admin_password_hash": "efgh",
  "settings": { "host": "127.0.0.1", "port": 8787 },
  "accounts": {
    "acc_pro_dirty": {
      "id": "acc_pro_dirty",
      "email": "pro@example.com",
      "subject": "sub_pro_dirty",
      "enabled": true,
      "access_token": "at_1",
      "refresh_token": "rt_1",
      "subscription": {
        "source": "official",
        "rpc": "GetUserStatus",
        "status": "ok",
        "tier": "pro"
      },
      "model_states": {
        "gemini-neon": { "state": "rejected", "error_code": "ROBIN_UPSTREAM_PRECONDITION" },
        "gemini-hydrogen": { "state": "verified", "mode": 1 }
      }
    }
  },
  "api_keys": {}
}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(dirtyJSON), 0o600); err != nil {
		t.Fatalf("write dirty state.json: %v", err)
	}
	s, err := Open(dir, "")
	if err != nil {
		t.Fatalf("Open dirty state: %v", err)
	}
	acc, ok := s.GetAccount("acc_pro_dirty")
	if !ok {
		t.Fatal("missing account after Open")
	}
	if _, hasRejected := acc.ModelStates["gemini-neon"]; hasRejected {
		t.Fatalf("expected stale rejected state to be auto-cleaned, still present: %+v", acc.ModelStates)
	}
	if ms, ok := acc.ModelStates["gemini-hydrogen"]; !ok || ms.State != "verified" {
		t.Fatalf("expected verified state to be preserved, got %+v", acc.ModelStates)
	}
	if acc.Subscription.ConfirmedTier() != "pro" {
		t.Fatalf("expected Pro subscription intact, got %+v", acc.Subscription)
	}
	// 再次重新打开确认自愈结果已持久化落盘
	s2, err := Open(dir, "")
	if err != nil {
		t.Fatalf("Re-open healed state: %v", err)
	}
	acc2, _ := s2.GetAccount("acc_pro_dirty")
	if _, hasRejected := acc2.ModelStates["gemini-neon"]; hasRejected {
		t.Fatalf("healed state did not persist across reload: %+v", acc2.ModelStates)
	}
}
