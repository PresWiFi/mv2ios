package iosbackup

import (
	"bytes"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/preswifi/mv2ios/internal/archive"
)

func files(t *testing.T, backup string) (sms, manifest []byte) {
	t.Helper()
	sms, err := os.ReadFile(filepath.Join(backup, storedPath(fileID(smsDomain, smsRelativePath))))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err = os.ReadFile(filepath.Join(backup, "Manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	return sms, manifest
}

func put(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A new backup made without moving the date on must still block undo.
func TestStaleUndoIsRefused(t *testing.T) {
	backup, arch, root := makeBackup(t), makeArchive(t), t.TempDir()
	res, err := Inject(backup, arch, Options{UndoRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	_, manifest := files(t, backup)
	newer := append(manifest, 0)
	put(t, filepath.Join(backup, "Manifest.db"), newer)
	if err := Undo(res.UndoDir); err == nil {
		t.Fatal("undo overwrote a changed backup")
	}
	if _, after := files(t, backup); !bytes.Equal(after, newer) {
		t.Fatal("Manifest.db was touched")
	}
}

func TestInterruptedRunIsRolledBack(t *testing.T) {
	backup, arch, root := makeBackup(t), makeArchive(t), t.TempDir()
	_, original := files(t, backup)
	res, err := Inject(backup, arch, Options{UndoRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	// Killed after sms.db was replaced and before Manifest.db was.
	put(t, filepath.Join(backup, "Manifest.db"), original)
	j, err := readJournal(res.UndoDir)
	if err != nil {
		t.Fatal(err)
	}
	j.Unfinished = true
	if err := writeJournal(res.UndoDir, j); err != nil {
		t.Fatal(err)
	}
	broken, err := Verify(backup, arch, VerifyOptions{})
	if err != nil || len(broken.ManifestProblems) == 0 {
		t.Fatalf("verify passed a bad manifest: %v", err)
	}

	dry, err := Inject(backup, arch, Options{DryRun: true, UndoRoot: root})
	if err != nil || dry.Messages != 4 {
		t.Fatalf("dry run: %+v, %v", dry, err)
	}
	again, err := Inject(backup, arch, Options{UndoRoot: root})
	if err != nil || again.Messages != 4 {
		t.Fatalf("rerun: %+v, %v", again, err)
	}
	good, err := Verify(backup, arch, VerifyOptions{})
	if err != nil || len(good.ManifestProblems) != 0 || good.Totals.Problems() != 0 {
		t.Fatalf("after rerun: %v %+v", good.ManifestProblems, good.Totals)
	}
}

func TestFailedSaveOfOriginalsDoesNotHideAGoodUndo(t *testing.T) {
	backup, arch, root := makeBackup(t), makeArchive(t), t.TempDir()
	good, err := Inject(backup, arch, Options{UndoRoot: root, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	copyOriginal = func(_, dst string) error {
		os.MkdirAll(filepath.Dir(dst), 0o700)
		os.WriteFile(dst, []byte("half"), 0o600)
		return errors.New("no space left on device")
	}
	defer func() { copyOriginal = copyFile }()
	if _, err := Inject(backup, arch, Options{UndoRoot: root}); err == nil {
		t.Fatal("inject succeeded")
	}
	if entries, _ := os.ReadDir(root); len(entries) != 1 {
		t.Fatalf("%d undo folders", len(entries))
	}
	// A newer folder whose originals are gone is passed over.
	bad := filepath.Join(root, "zzz")
	os.Mkdir(bad, 0o700)
	j, _ := readJournal(good.UndoDir)
	j.Created = j.Created.AddDate(1, 0, 0)
	if err := writeJournal(bad, j); err != nil {
		t.Fatal(err)
	}
	if latest, err := LatestUndo(root, backup); err != nil || latest != good.UndoDir {
		t.Fatalf("LatestUndo = %q, %v", latest, err)
	}
}

func TestLateAttachmentIsAdded(t *testing.T) {
	backup, arch, root := makeBackup(t), makeArchive(t), t.TempDir()
	if _, err := Inject(backup, arch, Options{UndoRoot: root}); err != nil {
		t.Fatal(err)
	}
	// The attachment that failed to download arrives, listed second.
	c, err := archive.ReadConversation(arch, "c1")
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(arch, "media", "c1", "m3-1.jpg"), []byte("found"))
	c.Messages[2].Attachments[1] = archive.Attachment{Path: "media/c1/m3-1.jpg", Name: "lost.jpg", MimeType: "image/jpeg", Size: 5}
	if err := archive.WriteConversation(arch, c); err != nil {
		t.Fatal(err)
	}
	res, err := Inject(backup, arch, Options{UndoRoot: root})
	if err != nil || res.Completed != 1 || res.Attachments != 1 || res.Messages != 0 {
		t.Fatalf("%+v, %v", res, err)
	}
	v, err := Verify(backup, arch, VerifyOptions{})
	if err != nil || v.Totals.Problems() != 0 || len(v.ManifestProblems) != 0 {
		t.Fatalf("%+v %v %v", v.Totals, v.ManifestProblems, err)
	}
	if again, err := Inject(backup, arch, Options{UndoRoot: root}); err != nil || again.Attachments != 0 {
		t.Fatalf("again: %+v, %v", again, err)
	}
}

// The kinds of undo journal: the current one, and the two older formats.
var journalKinds = []struct {
	name  string
	strip func(*journal)
}{
	{"current", func(*journal) {}},
	{"no file hashes", func(j *journal) { j.Original, j.Written = nil, nil }},
	{"oldest", func(j *journal) { j.Original, j.Written, j.SMSDigest, j.LastBackup = nil, nil, nil, time.Time{} }},
}

func dateBackup(t *testing.T, backup string, at time.Time) {
	t.Helper()
	writePlist(t, filepath.Join(backup, "Info.plist"), map[string]any{
		"Device Name": "Test iPhone", "Product Version": "18.0", "Last Backup Date": at})
}

func injectAs(t *testing.T, strip func(*journal)) (backup, undoDir string, sms, manifest []byte) {
	t.Helper()
	backup = makeBackup(t)
	dateBackup(t, backup, firstMessage)
	sms, manifest = files(t, backup)
	res, err := Inject(backup, makeArchive(t), Options{UndoRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	j, err := readJournal(res.UndoDir)
	if err != nil {
		t.Fatal(err)
	}
	strip(&j)
	if err := writeJournal(res.UndoDir, j); err != nil {
		t.Fatal(err)
	}
	return backup, res.UndoDir, sms, manifest
}

func TestUndoRefusesANewerBackup(t *testing.T) {
	smsPath := storedPath(fileID(smsDomain, smsRelativePath))
	for _, kind := range journalKinds {
		for _, change := range []struct {
			name, file string
			remove     bool
		}{
			{"rewritten Manifest.db", "Manifest.db", false},
			{"missing Manifest.db", "Manifest.db", true},
			{"missing sms.db", smsPath, true},
			{"rewritten sms.db", smsPath, false},
		} {
			t.Run(kind.name+"/"+change.name, func(t *testing.T) {
				backup, undoDir, _, _ := injectAs(t, kind.strip)
				dateBackup(t, backup, time.Now().Add(time.Hour))
				path := filepath.Join(backup, change.file)
				if change.remove {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else {
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					put(t, path, append(data, 0))
				}
				before := tree(t, backup, undoDir)
				if err := Undo(undoDir); err == nil {
					t.Fatal("undo overwrote a newer backup")
				}
				if !maps.Equal(before, tree(t, backup, undoDir)) {
					t.Fatal("a refused undo changed files")
				}
			})
		}
	}
}

// Killed after sms.db was replaced and before Manifest.db was.
func TestUndoOfAHalfFinishedInject(t *testing.T) {
	for _, kind := range journalKinds {
		t.Run(kind.name, func(t *testing.T) {
			backup, undoDir, sms, manifest := injectAs(t, func(j *journal) {
				kind.strip(j)
				j.Unfinished = true
			})
			put(t, filepath.Join(backup, "Manifest.db"), manifest)
			if err := Undo(undoDir); err != nil {
				t.Fatal(err)
			}
			gotSMS, gotManifest := files(t, backup)
			if !bytes.Equal(gotSMS, sms) || !bytes.Equal(gotManifest, manifest) {
				t.Fatal("undo did not restore the originals")
			}
		})
	}
}

// tree is the contents of every file under the given folders.
func tree(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(p)
			out[p] = string(data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}
