package main

import (
	"bytes"
	"crypto/sha256"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/preswifi/mv2ios/internal/iosbackup"
	"github.com/preswifi/mv2ios/internal/testfixture"
)

// snapshot hashes every file under dir.
func snapshot(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		out[p] = sha256.Sum256(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// cli builds the program and returns a way to run it with its own home folder.
func cli(t *testing.T) (run func(args ...string) (string, error), work string) {
	t.Helper()
	work = t.TempDir()
	bin := filepath.Join(work, "mv2ios")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "HOME="+work, "XDG_CONFIG_HOME="+filepath.Join(work, "config"))
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		return out.String(), err
	}, work
}

func TestEndToEnd(t *testing.T) {
	run, work := cli(t)
	// A "[" in a folder name must not be read as a pattern.
	backup, err := testfixture.Backup(filepath.Join(work, "back [ups]"))
	if err != nil {
		t.Fatal(err)
	}
	if err := testfixture.Archive(filepath.Join(work, "my [archive]"), 3000); err != nil {
		t.Fatal(err)
	}
	original := snapshot(t, backup)
	expect := func(want string, fail bool, args ...string) {
		t.Helper()
		out, err := run(args...)
		if (err != nil) != fail || !strings.Contains(out, want) {
			t.Fatalf("mv2ios %q: %v, want %q in:\n%s", args, err, want, out[max(0, len(out)-2000):])
		}
	}
	on := func(step string, more ...string) []string {
		args := []string{step, "-backup", backup}
		if step != "undo" {
			args = append(args, "-archive", "my [archive]")
		}
		return append(args, more...)
	}

	expect("Would add 3008 messages and 3 attachments across 3 conversations", false, on("inject")...)
	expect("-limit", false, on("inject", "-limit", "1")...)
	expect("Would add 3007 messages and 0 attachments", false, on("inject", "-no-attachments")...)
	expect("unexpected argument", true, on("inject", "oops", "-write")...)
	if !maps.Equal(original, snapshot(t, backup)) {
		t.Fatal("a dry run changed the backup")
	}
	expect("missing", true, on("verify")...)
	expect("nothing to undo", true, on("undo")...)

	// A relative backup path must still be undoable from elsewhere.
	rel, _ := filepath.Rel(work, backup)
	expect("Added 3008 messages and 3 attachments", false, "inject", "-backup", rel, "-archive", "my [archive]", "-write")
	injected := snapshot(t, backup)
	expect("Everything in the export is on the iPhone", false, on("verify", "-all", "-csv", "report.csv")...)
	csv, _ := os.ReadFile(filepath.Join(work, "report.csv"))
	if n := strings.Count(string(csv), "\n"); n != 5 {
		t.Fatalf("CSV has %d lines, want a header and 4 conversations:\n%s", n, csv)
	}
	expect("Added 0 messages", false, on("inject", "-write")...)
	if !maps.Equal(injected, snapshot(t, backup)) {
		t.Fatal("a second inject changed the backup")
	}
	expect("Restored the original", false, on("undo")...)
	if !maps.Equal(original, snapshot(t, backup)) {
		t.Fatal("undo did not restore the backup byte for byte")
	}

	// Two writes in a row keep separate originals and undo in order.
	expect("Added 3007 messages", false, on("inject", "-write", "-no-attachments", "-me", "extra@example.com")...)
	first := snapshot(t, backup)
	expect("Added", false, on("inject", "-write")...)
	expect("Restored", false, on("undo")...)
	if !maps.Equal(first, snapshot(t, backup)) {
		t.Fatal("undo of the second write did not return to the first")
	}

	// A copy of the same device's backup has nothing of its own to undo.
	other, err := testfixture.Backup(filepath.Join(work, "copy"))
	if err != nil {
		t.Fatal(err)
	}
	expect("nothing to undo", true, "undo", "-backup", other)

	// Once a new backup has been made into the folder, undo must not put old
	// files over it.
	if err := testfixture.Info(backup, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	sms := filepath.Join(backup, filepath.FromSlash(testfixture.SMSFile))
	data, _ := os.ReadFile(sms)
	if err := os.WriteFile(sms, append(data, 0), 0o600); err != nil {
		t.Fatal(err)
	}
	expect("a new backup was made", true, on("undo")...)
}

func TestCommandLine(t *testing.T) {
	run, work := cli(t)
	// Ask where this OS keeps settings and backups under the program's home
	// folder. Set only after the build, which needs the real one.
	t.Setenv("HOME", work)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(work, "config"))
	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		want string
		fail bool
		args []string
	}{
		{"mv2ios dev", false, []string{"--version"}},
		{"Steps, in order", false, []string{"help"}},
		{"unknown step", true, []string{"nope"}},
		{"no iPhone backups found", true, []string{"backups"}},
		{"no iPhone backups found", true, []string{"inject"}},
		{"not paired yet", true, []string{"export"}},
		{"not paired yet", true, []string{"unpair"}},
		{"unexpected argument", true, []string{"unpair", "now"}},
		{"cookies are missing", true, []string{"pair", "-cookies", "bad.txt"}},
	} {
		if err := os.WriteFile(filepath.Join(work, "bad.txt"), []byte("SID=a"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := run(c.args...)
		if (err != nil) != c.fail || !strings.Contains(out, c.want) {
			t.Errorf("mv2ios %q: %v, want %q in:\n%s", c.args, err, c.want, out)
		}
	}

	// "-h" must only print help, and a broken sign-in can still be removed.
	session := filepath.Join(config, "mv2ios", "session.json")
	os.MkdirAll(filepath.Dir(session), 0o700)
	os.WriteFile(session, []byte("not json"), 0o600)
	run("unpair", "-h")
	if _, err := os.Stat(session); err != nil {
		t.Fatal("unpair -h removed the sign-in")
	}
	if out, err := run("unpair"); err != nil {
		t.Fatalf("unpair: %v\n%s", err, out)
	}
	if _, err := os.Stat(session); !os.IsNotExist(err) {
		t.Fatal("unpair left the sign-in behind")
	}

	if _, err := testfixture.Backup(iosbackup.DefaultDirs()[0]); err != nil {
		t.Fatal(err)
	}
	if out, err := run("backups"); err != nil || !strings.Contains(out, "Test iPhone 📱") {
		t.Errorf("backups: %v\n%s", err, out)
	}
}
