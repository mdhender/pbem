// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package files

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

type fixture struct {
	t        *testing.T
	db       *store.Store
	filesDir string
	svc      *Service
	now      time.Time

	adminID  int64
	gmID     int64
	otherGM  int64
	morganID int64
	caseyID  int64

	gameID      int64
	otherGameID int64

	morganMemID int64
	caseyMemID  int64

	pos104 int64
	pos105 int64
	pos106 int64

	turn1 int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "pbem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	filesDir := filepath.Join(dir, "files")
	svc := New(db, filesDir)
	f := &fixture{
		t:        t,
		db:       db,
		filesDir: filesDir,
		svc:      svc,
		now:      time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC),
	}
	svc.now = func() time.Time { return f.now }

	err = db.Tx(t.Context(), func(conn *sqlite.Conn) error {
		ts := f.now.Unix()
		for _, stmt := range []string{
			`INSERT INTO accounts (id, email, display_name, password_hash, created_at, updated_at) VALUES
				(1, 'admin@example.com', 'Admin', 'x', ` + itoa(ts) + `, ` + itoa(ts) + `),
				(2, 'gm@example.com', 'GM One', 'x', ` + itoa(ts) + `, ` + itoa(ts) + `),
				(3, 'gm2@example.com', 'GM Two', 'x', ` + itoa(ts) + `, ` + itoa(ts) + `),
				(4, 'morgan@example.com', 'Morgan', 'x', ` + itoa(ts) + `, ` + itoa(ts) + `),
				(5, 'casey@example.com', 'Casey', 'x', ` + itoa(ts) + `, ` + itoa(ts) + `)`,
			`INSERT INTO site_roles (account_id, role, granted_at) VALUES (1, 'administrator', ` + itoa(ts) + `)`,
			`INSERT INTO games (id, slug, name, status, accept_late_orders, created_at) VALUES
				(1, 'olympia-g4', 'Olympia — G4', 'active', 0, ` + itoa(ts) + `),
				(2, 'tnyc-alpha', 'T''Nyc — Alpha', 'active', 0, ` + itoa(ts) + `)`,
			`INSERT INTO memberships (id, game_id, account_id, role, status, created_at) VALUES
				(1, 1, 2, 'gamemaster', 'active', ` + itoa(ts) + `),
				(2, 2, 3, 'gamemaster', 'active', ` + itoa(ts) + `),
				(3, 1, 4, 'player', 'active', ` + itoa(ts) + `),
				(4, 1, 5, 'player', 'active', ` + itoa(ts) + `)`,
			`INSERT INTO positions (id, game_id, identifier, display_name, status, created_at) VALUES
				(1, 1, '104', 'Westmarch', 'active', ` + itoa(ts) + `),
				(2, 1, '105', 'Black Company', 'active', ` + itoa(ts) + `),
				(3, 1, '106', 'Silver League', 'active', ` + itoa(ts) + `)`,
			`INSERT INTO position_assignments (id, game_id, position_id, membership_id, assigned_at) VALUES
				(1, 1, 1, 3, ` + itoa(ts) + `),
				(2, 1, 2, 3, ` + itoa(ts) + `),
				(3, 1, 3, 4, ` + itoa(ts) + `)`,
			`INSERT INTO turns (id, game_id, sequence, label, state, created_at, opened_at) VALUES
				(1, 1, 1, '17', 'open', ` + itoa(ts) + `, ` + itoa(ts) + `)`,
		} {
			if err := store.Exec(conn, stmt); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	f.adminID, f.gmID, f.otherGM, f.morganID, f.caseyID = 1, 2, 3, 4, 5
	f.gameID, f.otherGameID = 1, 2
	f.morganMemID, f.caseyMemID = 3, 4
	f.pos104, f.pos105, f.pos106 = 1, 2, 3
	f.turn1 = 1
	return f
}

func itoa(n int64) string {
	return time.Unix(n, 0).UTC().Format("") + formatInt(n)
}

func formatInt(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if err := f.db.Tx(f.t.Context(), func(conn *sqlite.Conn) error {
		return store.Exec(conn, query, args...)
	}); err != nil {
		f.t.Fatal(err)
	}
}

func countFilesOnDisk(t *testing.T, root string) int {
	t.Helper()
	var n int
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		return 0
	}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBlobStorePutOpenRemove(t *testing.T) {
	root := filepath.Join(t.TempDir(), "blobs")
	bs := NewBlobStore(root)

	content := []byte("move north\nbuild castle\n")
	meta, err := bs.Put(bytes.NewReader(content), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if !validStorageKey(meta.StorageKey) {
		t.Fatalf("unexpected storage key %q", meta.StorageKey)
	}
	wantSum := sha256.Sum256(content)
	if meta.SHA256 != hex.EncodeToString(wantSum[:]) {
		t.Errorf("sha256 = %s, want %x", meta.SHA256, wantSum)
	}
	if meta.SizeBytes != int64(len(content)) {
		t.Errorf("size = %d, want %d", meta.SizeBytes, len(content))
	}
	if !strings.HasPrefix(meta.ContentType, "text/plain") {
		t.Errorf("content type = %q, want text/plain", meta.ContentType)
	}

	f, err := bs.Open(meta.StorageKey)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("read %q, want %q", got, content)
	}

	// Oversized file is rejected and leaves no stray files.
	before := countFilesOnDisk(t, root)
	if _, err := bs.Put(bytes.NewReader(make([]byte, 100)), 50); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("oversized put err = %v, want ErrFileTooLarge", err)
	}
	if after := countFilesOnDisk(t, root); after != before {
		t.Errorf("files on disk = %d, want %d (leaked temp file)", after, before)
	}

	// Zero-byte file succeeds cleanly.
	emptyMeta, err := bs.Put(bytes.NewReader(nil), 50)
	if err != nil {
		t.Fatalf("empty put: %v", err)
	}
	if emptyMeta.SizeBytes != 0 {
		t.Errorf("empty size = %d, want 0", emptyMeta.SizeBytes)
	}

	// Invalid storage keys are refused.
	for _, bad := range []string{"", "../secret", "abc", strings.Repeat("Z", 48), strings.Repeat("a", 65)} {
		if _, err := bs.Open(bad); err == nil {
			t.Errorf("Open(%q) succeeded, want error", bad)
		}
		if err := bs.Remove(bad); err == nil {
			t.Errorf("Remove(%q) succeeded, want error", bad)
		}
	}

	if err := bs.Remove(meta.StorageKey); err != nil {
		t.Fatal(err)
	}
	if _, err := bs.Open(meta.StorageKey); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Open after Remove = %v, want os.ErrNotExist", err)
	}
}

func TestSanitizeFilename(t *testing.T) {
	good := map[string]string{
		"orders-17.txt":            "orders-17.txt",
		"dir/sub/orders-17.txt":    "orders-17.txt",
		`C:\fakepath\My Orders.go`: "My Orders.go",
		"résumé.txt":               "résumé.txt",
	}
	for raw, want := range good {
		got, err := sanitizeFilename(raw)
		if err != nil || got != want {
			t.Errorf("sanitizeFilename(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
	bad := []string{
		"",
		"   ",
		".",
		"..",
		"../..",
		"a/b/",
		"bad\x00name.txt",
		"bad\nname.txt",
		strings.Repeat("a", 256),
		string([]byte{0xff, 0xfe}),
	}
	for _, raw := range bad {
		if got, err := sanitizeFilename(raw); err == nil {
			t.Errorf("sanitizeFilename(%q) = %q, want error", raw, got)
		}
	}
}

func TestSafeContentType(t *testing.T) {
	for stored, want := range map[string]string{
		"text/html; charset=utf-8": "application/octet-stream",
		"application/xhtml+xml":    "application/octet-stream",
		"image/svg+xml":            "application/octet-stream",
		"text/javascript":          "application/octet-stream",
		"application/xml":          "application/octet-stream",
		"text/plain; charset=utf-8": "text/plain; charset=utf-8",
		"image/png":                "image/png",
		"application/pdf":          "application/pdf",
		"":                         "application/octet-stream",
	} {
		if got := SafeContentType(stored); got != want {
			t.Errorf("SafeContentType(%q) = %q, want %q", stored, got, want)
		}
	}
}

func TestOrderUploadReplaceDeleteLifecycle(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	// Upload two files in one batch.
	res, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "orders-17.txt", Reader: strings.NewReader("move 104 north\n")},
		{Filename: "notes.txt", Reader: strings.NewReader("note v1\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.AddedCount != 2 || res.ReplacedCount != 0 || len(res.Uploaded) != 2 {
		t.Fatalf("upload result = %+v", res)
	}
	origOrdersID := res.Uploaded[0].ID
	notesID := res.Uploaded[1].ID

	// Player lists active orders for the turn.
	byPos, err := f.svc.PlayerOrdersForTurn(ctx, f.morganID, f.gameID, f.turn1)
	if err != nil {
		t.Fatal(err)
	}
	if len(byPos[f.pos104]) != 2 || len(byPos[f.pos105]) != 0 {
		t.Fatalf("byPos = %+v", byPos)
	}

	// Replace orders-17.txt with different casing -> version 2, old version soft-deleted.
	f.now = f.now.Add(5 * time.Minute)
	res2, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "ORDERS-17.TXT", Reader: strings.NewReader("move 104 south\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.AddedCount != 0 || res2.ReplacedCount != 1 {
		t.Fatalf("replace result = %+v", res2)
	}
	v2 := res2.Uploaded[0]
	if v2.Version != 2 || v2.ReplacesFileID != origOrdersID {
		t.Errorf("v2 = %+v, want version 2 replacing %d", v2, origOrdersID)
	}

	// Player cannot download the replaced (soft-deleted) version, can download v2.
	if _, _, err := f.svc.OpenPlayerOrder(ctx, f.morganID, f.gameID, origOrdersID); !errors.Is(err, ErrNotFound) {
		t.Errorf("OpenPlayerOrder(replaced) = %v, want ErrNotFound", err)
	}
	dl, fh, err := f.svc.OpenPlayerOrder(ctx, f.morganID, f.gameID, v2.ID)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(fh)
	_ = fh.Close()
	if string(body) != "move 104 south\n" || dl.File.OriginalName != "ORDERS-17.TXT" {
		t.Errorf("downloaded = (%q, %q)", dl.File.OriginalName, body)
	}

	// Delete notes.txt: IsLastFile is false because ORDERS-17.TXT remains.
	delView, err := f.svc.PlayerOrderForDelete(ctx, f.morganID, f.gameID, notesID)
	if err != nil {
		t.Fatal(err)
	}
	if delView.IsLastFile {
		t.Errorf("IsLastFile = true, want false")
	}
	f.now = f.now.Add(time.Minute)
	if err := f.svc.DeleteOrder(ctx, f.morganID, f.gameID, notesID); err != nil {
		t.Fatal(err)
	}

	// Now ORDERS-17.TXT is the last active file.
	delView2, err := f.svc.PlayerOrderForDelete(ctx, f.morganID, f.gameID, v2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !delView2.IsLastFile {
		t.Errorf("IsLastFile = false, want true")
	}

	// GM sees 1 current file and 2 previous versions (v1 orders + deleted notes),
	// and can still download the soft-deleted blobs from disk.
	sub, err := f.svc.GMPositionSubmission(ctx, f.gmID, f.gameID, f.turn1, f.pos104)
	if err != nil {
		t.Fatal(err)
	}
	if len(sub.Current) != 1 || len(sub.Previous) != 2 {
		t.Fatalf("GM submission current=%d previous=%d, want 1 and 2", len(sub.Current), len(sub.Previous))
	}
	_, prevFH, err := f.svc.OpenGMFile(ctx, f.gmID, f.gameID, origOrdersID)
	if err != nil {
		t.Fatal(err)
	}
	prevBody, _ := io.ReadAll(prevFH)
	_ = prevFH.Close()
	if string(prevBody) != "move 104 north\n" {
		t.Errorf("GM previous version body = %q, want %q", prevBody, "move 104 north\n")
	}

	// Verify audit events were recorded for upload, replace, and delete.
	var actions []string
	if err := f.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn, `SELECT action FROM audit_events ORDER BY id ASC`,
			func(stmt *sqlite.Stmt) error {
				actions = append(actions, stmt.ColumnText(0))
				return nil
			})
	}); err != nil {
		t.Fatal(err)
	}
	wantActions := []string{"order.upload", "order.upload", "order.replace", "order.delete"}
	if strings.Join(actions, ",") != strings.Join(wantActions, ",") {
		t.Errorf("audit actions = %v, want %v", actions, wantActions)
	}
}

func TestOrderTurnStateAndDeadlines(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	// Upload one order while open with no deadline.
	res, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "orders.txt", Reader: strings.NewReader("v1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	orderID := res.Uploaded[0].ID

	// Mismatched expectedTurnID is refused.
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, 999, []UploadInput{
		{Filename: "other.txt", Reader: strings.NewReader("x")},
	}); !errors.Is(err, ErrTurnNotAccepting) {
		t.Errorf("wrong turn err = %v, want ErrTurnNotAccepting", err)
	}

	// Set a deadline in the past with accept_late_orders = 0 -> upload & delete blocked.
	past := f.now.Add(-time.Hour).Unix()
	f.exec(`UPDATE turns SET deadline_at = ?1 WHERE id = ?2`, past, f.turn1)
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "late.txt", Reader: strings.NewReader("late")},
	}); !errors.Is(err, ErrDeadlinePassed) {
		t.Errorf("past deadline upload err = %v, want ErrDeadlinePassed", err)
	}
	if err := f.svc.DeleteOrder(ctx, f.morganID, f.gameID, orderID); !errors.Is(err, ErrOrderImmutable) {
		t.Errorf("past deadline delete err = %v, want ErrOrderImmutable", err)
	}

	// Enable late orders -> upload now succeeds!
	f.exec(`UPDATE games SET accept_late_orders = 1 WHERE id = ?1`, f.gameID)
	res2, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "late.txt", Reader: strings.NewReader("late")},
	})
	if err != nil {
		t.Fatalf("late order upload failed: %v", err)
	}

	// Lock the turn -> upload & delete blocked, download still allowed.
	f.exec(`UPDATE turns SET state = 'locked', locked_at = ?1 WHERE id = ?2`, f.now.Unix(), f.turn1)
	f.exec(`UPDATE files SET present_at_lock = CASE WHEN deleted_at IS NULL THEN 1 ELSE 0 END WHERE turn_id = ?1`, f.turn1)

	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "after-lock.txt", Reader: strings.NewReader("x")},
	}); !errors.Is(err, ErrNoOpenTurn) {
		t.Errorf("locked upload err = %v, want ErrNoOpenTurn", err)
	}
	if err := f.svc.DeleteOrder(ctx, f.morganID, f.gameID, res2.Uploaded[0].ID); !errors.Is(err, ErrOrderImmutable) {
		t.Errorf("locked delete err = %v, want ErrOrderImmutable", err)
	}
	_, fh, err := f.svc.OpenPlayerOrder(ctx, f.morganID, f.gameID, orderID)
	if err != nil {
		t.Fatalf("download locked order: %v", err)
	}
	_ = fh.Close()

	// Archived game rejects uploads even if a turn were open.
	f.exec(`UPDATE turns SET state = 'open', locked_at = NULL WHERE id = ?1`, f.turn1)
	f.exec(`UPDATE games SET status = 'archived' WHERE id = ?1`, f.gameID)
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "x.txt", Reader: strings.NewReader("x")},
	}); !errors.Is(err, ErrGameArchived) {
		t.Errorf("archived game upload err = %v, want ErrGameArchived", err)
	}
}

func TestOrderLimitsAndAtomicRollback(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.svc.SetMaxFileBytes(16)
	f.svc.maxFilesPerUpload = 2
	f.svc.maxActiveOrders = 2

	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, nil); !errors.Is(err, ErrNoFiles) {
		t.Errorf("empty upload err = %v, want ErrNoFiles", err)
	}
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "a.txt", Reader: strings.NewReader("1")},
		{Filename: "A.TXT", Reader: strings.NewReader("2")},
	}); !errors.Is(err, ErrDuplicateFilename) {
		t.Errorf("dup filename err = %v, want ErrDuplicateFilename", err)
	}
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "a.txt", Reader: strings.NewReader("1")},
		{Filename: "b.txt", Reader: strings.NewReader("2")},
		{Filename: "c.txt", Reader: strings.NewReader("3")},
	}); !errors.Is(err, ErrTooManyFiles) {
		t.Errorf("too many files err = %v, want ErrTooManyFiles", err)
	}

	// Second file exceeds limit -> first file's blob must be cleaned up!
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "good.txt", Reader: strings.NewReader("ok")},
		{Filename: "huge.txt", Reader: strings.NewReader(strings.Repeat("x", 32))},
	}); !errors.Is(err, ErrFileTooLarge) {
		t.Errorf("oversized batch err = %v, want ErrFileTooLarge", err)
	}
	if n := countFilesOnDisk(t, f.filesDir); n != 0 {
		t.Errorf("blobs on disk after failed batch = %d, want 0", n)
	}

	// Reach active order cap (2), verify 3rd distinct file is rejected cleanly without leaking blobs.
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "a.txt", Reader: strings.NewReader("1")},
		{Filename: "b.txt", Reader: strings.NewReader("2")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "c.txt", Reader: strings.NewReader("3")},
	}); !errors.Is(err, ErrTooManyActiveOrders) {
		t.Errorf("active cap err = %v, want ErrTooManyActiveOrders", err)
	}
	if n := countFilesOnDisk(t, f.filesDir); n != 2 {
		t.Errorf("blobs on disk after cap rejection = %d, want 2", n)
	}
	// Replacing an existing file while at cap is still allowed.
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "a.txt", Reader: strings.NewReader("1b")},
	}); err != nil {
		t.Fatalf("replace at cap failed: %v", err)
	}
}

func TestOrderAuthorizationTransfersAndRetirement(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	// Morgan uploads orders for 104 at T0.
	res1, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "morgan-orders.txt", Reader: strings.NewReader("morgan")},
	})
	if err != nil {
		t.Fatal(err)
	}
	morganFileID := res1.Uploaded[0].ID

	// Site admin, other game's GM, and Casey (different position) are denied.
	for _, actor := range []int64{f.adminID, f.otherGM, f.caseyID} {
		if _, _, err := f.svc.OpenPlayerOrder(ctx, actor, f.gameID, morganFileID); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d OpenPlayerOrder = %v, want ErrForbidden", actor, err)
		}
		if _, _, err := f.svc.OpenGMFile(ctx, actor, f.gameID, morganFileID); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d OpenGMFile = %v, want ErrForbidden", actor, err)
		}
		if _, err := f.svc.GMPositionSubmission(ctx, actor, f.gameID, f.turn1, f.pos104); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d GMPositionSubmission = %v, want ErrForbidden", actor, err)
		}
	}
	// Casey cannot upload to Morgan's position 104 or delete Morgan's file.
	if _, err := f.svc.UploadOrders(ctx, f.caseyID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "spoof.txt", Reader: strings.NewReader("x")},
	}); !errors.Is(err, ErrPositionNotHeld) {
		t.Errorf("Casey upload to 104 = %v, want ErrPositionNotHeld", err)
	}
	if err := f.svc.DeleteOrder(ctx, f.caseyID, f.gameID, morganFileID); !errors.Is(err, ErrForbidden) {
		t.Errorf("Casey delete Morgan's order = %v, want ErrForbidden", err)
	}

	// Transfer position 104 from Morgan to Casey at T1.
	f.now = f.now.Add(10 * time.Minute)
	t1 := f.now.Unix()
	f.exec(`UPDATE position_assignments SET ended_at = ?1 WHERE id = 1`, t1)
	f.exec(`INSERT INTO position_assignments (game_id, position_id, membership_id, assigned_at) VALUES (1, 1, 4, ?1)`, t1)

	// Casey (new controller) can download Morgan's earlier order (orders follow the position)
	// and upload new orders at T2.
	_, fh, err := f.svc.OpenPlayerOrder(ctx, f.caseyID, f.gameID, morganFileID)
	if err != nil {
		t.Fatalf("new controller download failed: %v", err)
	}
	_ = fh.Close()

	f.now = f.now.Add(10 * time.Minute)
	res2, err := f.svc.UploadOrders(ctx, f.caseyID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "casey-orders.txt", Reader: strings.NewReader("casey")},
	})
	if err != nil {
		t.Fatal(err)
	}
	caseyFileID := res2.Uploaded[0].ID

	// Morgan (former controller) retains read-only download of morgan-orders.txt (from T0),
	// cannot download casey-orders.txt (from T2), and cannot upload/delete for 104.
	_, fh, err = f.svc.OpenPlayerOrder(ctx, f.morganID, f.gameID, morganFileID)
	if err != nil {
		t.Fatalf("former controller historical download failed: %v", err)
	}
	_ = fh.Close()
	if _, _, err := f.svc.OpenPlayerOrder(ctx, f.morganID, f.gameID, caseyFileID); !errors.Is(err, ErrForbidden) {
		t.Errorf("former controller download of later file = %v, want ErrForbidden", err)
	}
	if err := f.svc.DeleteOrder(ctx, f.morganID, f.gameID, morganFileID); !errors.Is(err, ErrForbidden) {
		t.Errorf("former controller delete = %v, want ErrForbidden", err)
	}

	// Retire Morgan: cannot upload/delete, still sees historical morgan-orders.txt.
	f.exec(`UPDATE position_assignments SET ended_at = ?1 WHERE membership_id = ?2 AND ended_at IS NULL`, f.now.Unix(), f.morganMemID)
	f.exec(`UPDATE memberships SET status = 'retired', retired_at = ?1 WHERE id = ?2`, f.now.Unix(), f.morganMemID)

	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos105, f.turn1, []UploadInput{
		{Filename: "x.txt", Reader: strings.NewReader("x")},
	}); !errors.Is(err, ErrPlayerRetired) {
		t.Errorf("retired upload = %v, want ErrPlayerRetired", err)
	}
	hist, err := f.svc.PlayerHistoricalOrders(ctx, f.morganID, f.gameID)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 1 || hist[0].File.ID != morganFileID {
		t.Errorf("retired historical orders = %+v, want only %d", hist, morganFileID)
	}
	_, fh, err = f.svc.OpenPlayerOrder(ctx, f.morganID, f.gameID, morganFileID)
	if err != nil {
		t.Fatalf("retired player download failed: %v", err)
	}
	_ = fh.Close()
}
