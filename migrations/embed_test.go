package migrations

import (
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
	if want := []string{"0001", "0002"}; strings.Join(versions, ",") != strings.Join(want, ",") {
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
