package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/oauth"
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

	rawState, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	if strings.Contains(string(rawState), plain) {
		t.Fatal("new API key plaintext must not be persisted")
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
	if len(listed) != 1 || listed[0].Secret != "" {
		t.Fatalf("key list must redact secrets, got %+v", listed)
	}
	if _, err := s2.RevealAPIKeySecret(keyRec.ID); !errors.Is(err, ErrAPIKeySecretUnavailable) {
		t.Fatalf("new key must not allow later reveal, got %v", err)
	}
	// Exercise explicit reveal for a pre-upgrade key that still has a stored secret.
	s2.mu.Lock()
	s2.state.APIKeys[keyRec.ID].Secret = plain
	s2.mu.Unlock()
	if revealed, err := s2.RevealAPIKeySecret(keyRec.ID); err != nil || revealed != plain {
		t.Fatalf("legacy reveal failed: secretMatch=%v err=%v", revealed == plain, err)
	}
	if listed = s2.ListAPIKeys(); listed[0].Secret != "" {
		t.Fatalf("reveal must not make list return secret: %+v", listed)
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

func newPersistenceTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir, "admin-pass-123")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := s.UpsertAccount(&AccountRecord{
		ID:           "acc_persist",
		Email:        "persist@example.test",
		Subject:      "sub_persist",
		Label:        "Persist",
		Enabled:      true,
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Source: "official", Status: "ok", Tier: "pro"},
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	return s, dir
}

func readPersistedState(t *testing.T, dir string) PersistedState {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("ReadFile(state.json): %v", err)
	}
	var state PersistedState
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("Unmarshal(state.json): %v", err)
	}
	return state
}

func TestStoreCandidatePersistsOnlyAfterSuccessWithWriteFailure(t *testing.T) {
	s, dir := newPersistenceTestStore(t)
	beforeSettings := s.Settings()
	beforeAccount, _ := s.GetAccount("acc_persist")

	s.writeFile = func(string, []byte, os.FileMode) error { return errors.New("simulated write failure") }
	if _, err := s.UpdateSettings(func(cfg *Settings) error {
		cfg.LogLevel = "debug"
		cfg.OutboundProxy = "http://127.0.0.1:9999"
		return nil
	}); err == nil {
		t.Fatal("UpdateSettings must return write failure")
	}
	if got := s.Settings(); !reflect.DeepEqual(got, beforeSettings) {
		t.Fatalf("settings leaked into memory after write failure: got=%+v want=%+v", got, beforeSettings)
	}
	if _, err := s.UpdateAccount("acc_persist", func(a *AccountRecord) error {
		a.Label = "should-not-stick"
		a.AccessToken = "new-access"
		return nil
	}); err == nil {
		t.Fatal("UpdateAccount must return write failure")
	}
	gotAccount, _ := s.GetAccount("acc_persist")
	if !reflect.DeepEqual(gotAccount, beforeAccount) {
		t.Fatalf("account leaked into memory after write failure: got=%+v want=%+v", gotAccount, beforeAccount)
	}
	if disk := readPersistedState(t, dir); disk.Settings.LogLevel != beforeSettings.LogLevel || disk.Accounts["acc_persist"].Label != beforeAccount.Label {
		t.Fatalf("disk changed after write failure: %+v / %+v", disk.Settings, disk.Accounts["acc_persist"])
	}
	s.writeFile = nil
	if err := s.SetLastRunVersion("unrelated-save"); err != nil {
		t.Fatalf("unrelated save after failure: %v", err)
	}
	if got := s.Settings(); !reflect.DeepEqual(got, beforeSettings) {
		t.Fatalf("unrelated save carried failed settings change: got=%+v want=%+v", got, beforeSettings)
	}
	gotAccount, _ = s.GetAccount("acc_persist")
	if !reflect.DeepEqual(gotAccount, beforeAccount) {
		t.Fatalf("unrelated save carried failed account change: got=%+v want=%+v", gotAccount, beforeAccount)
	}
	if disk := readPersistedState(t, dir); disk.LastRunVersion != "unrelated-save" || disk.Settings.LogLevel != beforeSettings.LogLevel {
		t.Fatalf("unexpected persisted state after unrelated save: %+v", disk)
	}
}

func TestStoreCandidatePersistsOnlyAfterSuccessWithRenameFailure(t *testing.T) {
	s, dir := newPersistenceTestStore(t)
	beforeSettings := s.Settings()
	beforeAccount, _ := s.GetAccount("acc_persist")

	s.renameFile = func(string, string) error { return errors.New("simulated rename failure") }
	if _, err := s.UpdateSettings(func(cfg *Settings) error {
		cfg.MaxConcurrent = 2
		return nil
	}); err == nil {
		t.Fatal("UpdateSettings must return rename failure")
	}
	if got := s.Settings(); !reflect.DeepEqual(got, beforeSettings) {
		t.Fatalf("settings changed after rename failure: got=%+v want=%+v", got, beforeSettings)
	}
	if _, err := s.UpdateAccount("acc_persist", func(a *AccountRecord) error {
		a.Label = "rename-failed"
		return nil
	}); err == nil {
		t.Fatal("UpdateAccount must return rename failure")
	}
	gotAccount, _ := s.GetAccount("acc_persist")
	if !reflect.DeepEqual(gotAccount, beforeAccount) {
		t.Fatalf("account changed after rename failure: got=%+v want=%+v", gotAccount, beforeAccount)
	}
	if disk := readPersistedState(t, dir); disk.Settings.MaxConcurrent != beforeSettings.MaxConcurrent || disk.Accounts["acc_persist"].Label != beforeAccount.Label {
		t.Fatalf("disk changed after rename failure")
	}
	s.renameFile = nil
	if err := s.SetLastRunVersion("after-rename-failure"); err != nil {
		t.Fatalf("unrelated save after rename failure: %v", err)
	}
	if got := s.Settings(); !reflect.DeepEqual(got, beforeSettings) {
		t.Fatalf("unrelated save carried failed settings after rename failure: got=%+v want=%+v", got, beforeSettings)
	}
	if disk := readPersistedState(t, dir); disk.LastRunVersion != "after-rename-failure" || disk.Settings.MaxConcurrent != beforeSettings.MaxConcurrent {
		t.Fatalf("unexpected persisted state after unrelated rename recovery: %+v", disk)
	}
}

func TestStoreCandidateDeepCopyAndConcurrentReadWrite(t *testing.T) {
	s, _ := newPersistenceTestStore(t)
	seedSub := oauth.SubscriptionInfo{Source: "official", Status: "ok", Tier: "pro", NativeTier: intPtr(2)}
	seedQuota := oauth.QuotaInfo{
		Source:           "official",
		Status:           "ok",
		RemainingPercent: floatPtr(12.5),
		Refills:          []oauth.QuotaRefill{{SourcePath: "r", RefillAt: "t", FeatureMode: intPtr(7)}},
	}
	if _, err := s.UpdateAccount("acc_persist", func(a *AccountRecord) error {
		a.Subscription = seedSub
		a.Quota = seedQuota
		return nil
	}); err != nil {
		t.Fatalf("seed nested pointers: %v", err)
	}
	seedSub.NativeTier = nil
	seedSub.Tier = "free"
	seedQuota.RemainingPercent = nil
	seedQuota.Refills[0].FeatureMode = nil
	gotSeed, _ := s.GetAccount("acc_persist")
	if gotSeed.Subscription.NativeTier == nil || *gotSeed.Subscription.NativeTier != 2 || gotSeed.Subscription.Tier != "pro" || gotSeed.Quota.RemainingPercent == nil || *gotSeed.Quota.RemainingPercent != 12.5 || len(gotSeed.Quota.Refills) != 1 || gotSeed.Quota.Refills[0].SourcePath != "r" || gotSeed.Quota.Refills[0].RefillAt != "t" {
		var nt, rem int
		if gotSeed.Subscription.NativeTier != nil {
			nt = *gotSeed.Subscription.NativeTier
		}
		if gotSeed.Quota.RemainingPercent != nil {
			rem = int(*gotSeed.Quota.RemainingPercent)
		}
		t.Fatalf("seed update was not fully isolated: nativeTier=%d tier=%s rem=%d len=%d", nt, gotSeed.Subscription.Tier, rem, len(gotSeed.Quota.Refills))
	}
	exposedSub, exposedQuota := gotSeed.Subscription, gotSeed.Quota
	exposedSub.Tier = "free"
	*exposedSub.NativeTier = 99
	*exposedQuota.RemainingPercent = 99
	gotSeed, _ = s.GetAccount("acc_persist")
	if gotSeed.Subscription.Tier != "pro" || *gotSeed.Subscription.NativeTier != 2 || *gotSeed.Quota.RemainingPercent != 12.5 || gotSeed.Quota.Refills[0].SourcePath != "r" {
		t.Fatalf("mutating returned account copy changed store: %+v %+v", gotSeed.Subscription, gotSeed.Quota)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = s.UpdateSettings(func(cfg *Settings) error {
					cfg.MaxConcurrent = (i+j)%128 + 1
					cfg.ModelAliases = map[string]string{"a": "gemini-neon"}
					return nil
				})
				_, _ = s.GetAccount("acc_persist")
			}
		}(i)
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = s.UpdateAccount("acc_persist", func(a *AccountRecord) error {
					a.Label = fmt.Sprintf("label-%d-%d", i, j)
					return nil
				})
				_ = s.ListAccounts()
			}
		}(i)
	}
	wg.Wait()
	if got := s.Settings().ModelAliases["a"]; got != "gemini-neon" {
		t.Fatalf("concurrent settings update lost: %+v", s.Settings())
	}
	if acc, ok := s.GetAccount("acc_persist"); !ok || acc.Subscription.NativeTier == nil || len(acc.Quota.Refills) != 1 || acc.Quota.Refills[0].SourcePath != "r" {
		t.Fatalf("account disappeared or nested values lost during concurrent access: %+v", acc)
	}
}

func intPtr(v int) *int           { return &v }
func floatPtr(v float64) *float64 { return &v }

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

func TestStoreUpdateAccountIfChangedSkipsDiskWriteWhenUnchanged(t *testing.T) {
	s, err := Open(t.TempDir(), "secret123")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	acc, err := s.UpsertAccount(&AccountRecord{
		ID:          "acc_noop",
		Email:       "noop@example.com",
		Subject:     "sub_noop",
		Enabled:     true,
		AccessToken: "tok_1",
	})
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	writes := 0
	s.SetWriteFailureForTest(func(path string, data []byte, perm os.FileMode) error {
		writes++
		return os.WriteFile(path, data, perm)
	})
	defer s.SetWriteFailureForTest(nil)

	got, changed, err := s.UpdateAccountIfChanged(acc.ID, func(a *AccountRecord) (bool, error) {
		a.LastErrorCode = "IGNORED_MUTATION"
		return false, nil
	})
	if err != nil || changed {
		t.Fatalf("expected unchanged without error, changed=%v err=%v", changed, err)
	}
	if writes != 0 {
		t.Fatalf("expected 0 disk writes when unchanged, got %d", writes)
	}
	if got.LastErrorCode != "" {
		t.Fatalf("unchanged mutation leaked into state: %+v", got)
	}

	got, changed, err = s.UpdateAccountIfChanged(acc.ID, func(a *AccountRecord) (bool, error) {
		a.LastErrorCode = "ROBIN_QUOTA_DEPLETED"
		return true, nil
	})
	if err != nil || !changed {
		t.Fatalf("expected changed=true, changed=%v err=%v", changed, err)
	}
	if writes != 1 || got.LastErrorCode != "ROBIN_QUOTA_DEPLETED" {
		t.Fatalf("expected 1 disk write and persisted code, writes=%d got=%+v", writes, got)
	}
}

func TestStoreRejectsFutureVersionAndReturnsQuotaEventPersistError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"version":99}`), 0o600); err != nil {
		t.Fatalf("write future state: %v", err)
	}
	if _, err := Open(dir, ""); err == nil || !strings.Contains(err.Error(), "unsupported future state.json version") {
		t.Fatalf("expected future state version error, got %v", err)
	}

	dir2 := t.TempDir()
	s, err := Open(dir2, "admin-pass")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s.SetWriteFailureForTest(func(path string, data []byte, perm os.FileMode) error {
		return errors.New("disk full")
	})
	defer s.SetWriteFailureForTest(nil)
	if err := s.RecordQuotaEvent(QuotaEvent{AccountID: "acc_1", Summary: "quota_depleted", Abnormal: true}); err == nil {
		t.Fatal("expected RecordQuotaEvent to propagate persistence error")
	}
}
