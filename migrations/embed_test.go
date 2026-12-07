package migrations

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

func TestEmbeddedFiles(t *testing.T) {
	files, err := fs.Glob(FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	versioned := regexp.MustCompile(`^\d{4}_[a-z0-9_]+\.sql$`)
	repeatable := regexp.MustCompile(`^R__[a-z0-9_]+\.sql$`)
	var versions []string
	for _, f := range files {
		switch {
		case versioned.MatchString(f):
			versions = append(versions, f[:4])
		case repeatable.MatchString(f):
		default:
			t.Errorf("unexpected migration file name %q", f)
		}
		data, err := fs.ReadFile(FS, f)
		if err != nil || len(strings.TrimSpace(string(data))) == 0 {
			t.Errorf("%s is empty or unreadable: %v", f, err)
		}
	}
	if want := []string{"0001", "0002", "0003", "0004", "0005"}; strings.Join(versions, ",") != strings.Join(want, ",") {
		t.Errorf("versions = %v, want %v", versions, want)
	}
	if _, err := fs.Stat(FS, DemoSeedFile); err != nil {
		t.Errorf("demo seed %s missing: %v", DemoSeedFile, err)
	}
}

func TestInitDeclaresEveryTaskStatus(t *testing.T) {
	data, err := fs.ReadFile(FS, "0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"DISPATCHED", "IN_PROGRESS", "WAITING_APPROVAL", "REVISION_REQUESTED",
		"REVISING", "APPROVED", "COMPLETED", "FAILED"} {
		if !strings.Contains(string(data), "'"+s+"'") {
			t.Errorf("tasks.status CHECK constraint does not list %s", s)
		}
	}
}

// TestReleasedMigrationsAreFrozen pins the SHA-256 of every released
// versioned migration: deployed databases have these checksums recorded and
// the migrator refuses to start when a file changes. Add a new version
// instead of editing one of these.
func TestReleasedMigrationsAreFrozen(t *testing.T) {
	for file, want := range map[string]string{
		"0001_init.sql":                                "897e9ab3d6f88df2de64e71df7d933ea242bc87844f8bb1bc316007c000d70fd",
		"0002_seed_org.sql":                            "c8604bacdfd53d573a1fe4368576bf9cedab9fd95dbc5d6bdf17f6aec629d2ab",
		"0003_durable_inbox_and_conversations.sql":     "ca5c0d1990eafd3b9c8aa0aea6c1a0396e7f57e3aef463d25ef03da277523485",
		"0004_delivery_attempts_and_closure_claim.sql": "4f0bc1702ceb10ad2c86903f8b2fa2e8a8934b8391fd1e5ebf5764c22a856ec4",
	} {
		data, err := fs.ReadFile(FS, file)
		if err != nil {
			t.Fatal(err)
		}
		if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != want {
			t.Errorf("%s was modified after its release", file)
		}
	}
}
