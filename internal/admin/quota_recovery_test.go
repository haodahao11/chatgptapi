package admin

import (
	"path/filepath"
	"testing"
)

func TestQuotaRecoveryReleasesUnfetchedImageTask(t *testing.T) {
	t.Setenv("CHATGPT2API_KEY_ENCRYPTION_SECRET", "test-user-key-encryption-secret-32-bytes")
	store, err := Open(filepath.Join(t.TempDir(), "admin.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	created, err := store.CreateManagedUserKeys(UserKeyInput{Name: "未取回图片恢复测试", Count: 1, AllowImage: true, ImageLimit: 1})
	if err != nil {
		t.Fatal(err)
	}
	item, err := store.AuthenticateUserKey(created.RawKeys[0])
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := store.ReserveUserKeyQuota(item.ID, "image", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveImageTask(map[string]any{
		"id": "recovery-unfetched-image", "owner_id": item.ID, "status": "running",
		"quota_reservation_id": reservation.ID, "results": []any{map[string]any{"url": "/images/result.png"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecoverQuotaReservations(); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := store.db.QueryRow(`SELECT state FROM quota_reservations WHERE id=?`, reservation.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "released" {
		t.Fatalf("重启后未取回图片的预留应释放，状态=%q", state)
	}
	item, err = store.AuthenticateUserKey(created.RawKeys[0])
	if err != nil {
		t.Fatal(err)
	}
	if item.ImageUsed != 0 {
		t.Fatalf("未取回图片不应扣额度，已用=%d", item.ImageUsed)
	}
	if _, err := store.ReserveUserKeyQuota(item.ID, "image", 1); err != nil {
		t.Fatalf("重启后额度未恢复可用：%v", err)
	}
}
