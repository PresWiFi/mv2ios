package iosbackup

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/preswifi/mv2ios/internal/archive"
)

type Options struct {
	// DryRun does all the work on scratch copies and reports what would
	// change, without touching the backup.
	DryRun bool
	// UndoRoot is where the original files are kept so Undo can put them back.
	UndoRoot string
	// SelfAddresses are extra numbers or email addresses that belong to the
	// phone's owner, on top of the ones found automatically.
	SelfAddresses []string
	// NoAttachments leaves out attachment files; messages that are only an
	// attachment are left out too.
	NoAttachments bool
	// Limit imports at most this many conversations (0 means all).
	Limit int
	Logf  func(format string, args ...any)
}

type Result struct {
	Conversations        int
	NewChats             int
	SkippedConversations int
	Messages             int
	Duplicates           int
	// Repaired counts messages from an earlier mv2ios run that showed as
	// empty bubbles and now have their text fixed.
	Repaired int
	// Moved counts messages from an earlier mv2ios run that were in the
	// wrong chat or marked with the wrong sender, and have been moved.
	Moved int
	// Completed counts messages from an earlier run that gained attachments
	// which were not there then.
	Completed int
	// RemovedChats counts group chats from an earlier run that were left
	// empty by the move and deleted.
	RemovedChats       int
	Attachments        int
	MissingAttachments int
	// OverLimit counts conversations left out because of Options.Limit.
	OverLimit int
	// UndoDir is empty when nothing was written to the backup.
	UndoDir string
}

type journal struct {
	BackupPath string    `json:"backup_path"`
	Created    time.Time `json:"created"`
	// Replaced files have their original saved next to the journal under the same name.
	Replaced []string `json:"replaced"`
	Added    []string `json:"added"`
	// LastBackup and SMSDigest describe the backup as inject left it, so Undo
	// can tell when a newer backup has since been made into the same folder.
	LastBackup time.Time `json:"last_backup,omitempty"`
	SMSDigest  []byte    `json:"sms_digest,omitempty"`
	// Original and Written are the SHA-1 of each replaced file before and
	// after inject. Journals from older versions have neither.
	Original map[string][]byte `json:"original,omitempty"`
	Written  map[string][]byte `json:"written,omitempty"`
	// Unfinished is set while the backup is being written to.
	Unfinished bool `json:"unfinished,omitempty"`
}

const journalName = "journal.json"

// normalizeNumber makes a phone number comparable with the ones Messages
// stores. ownerNumber is used to guess the country of numbers written without one.
func normalizeNumber(number, ownerNumber string) string {
	number = strings.TrimSpace(number)
	if strings.Contains(number, "@") {
		return strings.ToLower(number)
	}
	var b strings.Builder
	for i, r := range number {
		if (r >= '0' && r <= '9') || (r == '+' && i == 0) {
			b.WriteRune(r)
		}
	}
	digits := b.String()
	if digits == "" {
		// Alphanumeric senders ("AMAZON") have no digits to keep.
		return number
	}
	if strings.HasPrefix(ownerNumber, "+1") && !strings.HasPrefix(digits, "+") {
		switch {
		case len(digits) == 10:
			return "+1" + digits
		case len(digits) == 11 && digits[0] == '1':
			return "+" + digits
		}
	}
	return digits
}

func ownerNumber(convs []*archive.Conversation) string {
	for _, c := range convs {
		for _, p := range c.Participants {
			if p.IsMe && strings.HasPrefix(p.Number, "+") {
				return p.Number
			}
		}
	}
	return ""
}

// groupDisplayName returns the group's name only if someone actually named
// it. Unnamed groups arrive labelled with a list of their members, which
// Messages generates by itself and should not be stored as a title.
func groupDisplayName(c *archive.Conversation) string {
	if c.Name == "" {
		return ""
	}
	for _, p := range c.Others() {
		first, _, _ := strings.Cut(p.Name, " ")
		if (first == "" || !strings.Contains(c.Name, first)) && !strings.Contains(c.Name, p.Number) {
			return c.Name
		}
	}
	return ""
}

func attachmentName(a archive.Attachment) string {
	name := path.Base(strings.ReplaceAll(a.Name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || strings.ContainsRune(`/:*?"<>|`, r) {
			return '_'
		}
		return r
	}, name)
	ext := path.Ext(a.Path)
	if name == "" || name == "." || name == "_" {
		return "attachment" + ext
	}
	if path.Ext(name) == "" {
		name += ext
	}
	return name
}

// attachmentDevicePath mirrors the folder layout Messages uses on the phone.
func attachmentDevicePath(guid, name string) string {
	sum := sha1.Sum([]byte(guid))
	return path.Join(attachmentsRoot, fmt.Sprintf("%02x", sum[0]), fmt.Sprintf("%02d", sum[1]%16), guid, name)
}

type pendingCopy struct{ src, dst string }

// Inject adds the conversations in archiveDir to the Messages database inside
// the backup at backupDir.
func Inject(backupDir, archiveDir string, opts Options) (Result, error) {
	var res Result
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	// The undo journal must still make sense from another working directory.
	backupDir, err := filepath.Abs(backupDir)
	if err != nil {
		return res, err
	}
	info, err := ReadInfo(backupDir)
	if err != nil {
		return res, err
	}
	if info.Encrypted {
		return res, ErrEncrypted
	}
	convs, err := archive.Load(archiveDir)
	if err != nil {
		return res, err
	}

	source := backupDir // where the current Manifest.db and sms.db are read from
	if undoDir, err := LatestUndo(opts.UndoRoot, backupDir); err == nil {
		if source, err = recoverInterrupted(undoDir, backupDir, opts.DryRun, logf); err != nil {
			return res, err
		}
	}

	smsStored := storedPath(fileID(smsDomain, smsRelativePath))
	work, err := os.MkdirTemp("", "mv2ios-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(work)
	workManifest := filepath.Join(work, "Manifest.db")
	workSMS := filepath.Join(work, "sms.db")
	if err := copyFile(filepath.Join(source, "Manifest.db"), workManifest); err != nil {
		return res, fmt.Errorf("read backup manifest: %w", err)
	}
	if err := copyFile(filepath.Join(source, smsStored), workSMS); err != nil {
		return res, fmt.Errorf("the backup has no Messages database: %w", err)
	}

	now := time.Now()
	manifestDB, err := openSQLite(workManifest)
	if err != nil {
		return res, err
	}
	defer manifestDB.Close()
	manifestTx, err := manifestDB.Begin()
	if err != nil {
		return res, fmt.Errorf("open backup manifest: %w", err)
	}
	defer manifestTx.Rollback()
	man, err := newManifest(manifestTx, now)
	if err != nil {
		return res, err
	}
	if rec, err := parseMBFile(man.template); err != nil {
		return res, fmt.Errorf("read backup manifest: %w", err)
	} else if rec.isEncrypted() {
		return res, ErrEncrypted
	}

	smsSQL, err := openSQLite(workSMS)
	if err != nil {
		return res, err
	}
	defer smsSQL.Close()
	smsTx, err := smsSQL.Begin()
	if err != nil {
		return res, fmt.Errorf("open Messages database: %w", err)
	}
	defer smsTx.Rollback()
	sms, err := openSMS(smsTx)
	if err != nil {
		return res, fmt.Errorf("open Messages database: %w", err)
	}

	ppl := identify(convs, opts.SelfAddresses)
	for _, addr := range ppl.detected {
		logf("Treating %s as you: its messages count as sent by you, and it is not added as a group member.", addr)
	}
	owner := ppl.owner
	var copies []pendingCopy
	// attach stores one attachment file and joins it to a message.
	attach := func(a archive.Attachment, attGUID string, rowID int64, fromMe bool, at time.Time) error {
		src := archivePath(archiveDir, a.Path)
		digest, size, err := sha1File(src)
		if err != nil {
			return err
		}
		name := attachmentName(a)
		devicePath := attachmentDevicePath(attGUID, name)
		id, err := man.addFile(mediaDomain, devicePath, size, digest)
		if err != nil {
			return fmt.Errorf("register attachment: %w", err)
		}
		copies = append(copies, pendingCopy{src: src, dst: storedPath(id)})
		res.Attachments++
		return sms.addAttachment(newAttachment{
			guid:       attGUID,
			messageID:  rowID,
			devicePath: devicePath,
			name:       name,
			mimeType:   a.MimeType,
			size:       size,
			outgoing:   fromMe,
			at:         at,
		})
	}
	var rooms []string
	taken := 0
	for _, conv := range convs {
		cp := ppl.plan(conv)
		rooms = append(rooms, groupRoom(conv.ID))
		if len(cp.members) == 0 || len(conv.Messages) == 0 {
			res.SkippedConversations++
			continue
		}
		if opts.Limit > 0 && taken >= opts.Limit {
			res.OverLimit++
			continue
		}
		// Do not create a chat that would get no messages.
		if !slices.ContainsFunc(conv.Messages, func(m archive.Message) bool {
			if m.Text != "" || m.Subject != "" {
				return true
			}
			usable, _ := usableAttachments(archiveDir, m)
			return !opts.NoAttachments && len(usable) > 0
		}) {
			res.SkippedConversations++
			continue
		}
		taken++

		var chatID, directHandle int64
		var roomName string
		var isNew bool
		if cp.isGroup {
			var chat groupChat
			if chat, isNew, err = sms.groupChatFor(conv.ID, groupDisplayName(conv), cp.members); err != nil {
				return res, err
			}
			chatID, roomName = chat.id, chat.roomName
		} else if chatID, directHandle, isNew, err = sms.directChat(cp.members[0]); err != nil {
			return res, err
		}
		existing, err := sms.existingMessages(chatID)
		if err != nil {
			return res, err
		}

		added := 0
		for _, msg := range conv.Messages {
			fromMe := cp.fromMe(msg)
			guid := derivedGUID("message", msg.ID)
			usable, missing := usableAttachments(archiveDir, msg)
			if opts.NoAttachments {
				usable, missing = nil, 0
			}
			attGUIDs := make([]string, len(usable))
			for i := range usable {
				attGUIDs[i] = derivedGUID("attachment", fmt.Sprintf("%s#%d", msg.ID, i))
			}
			handleID := directHandle
			if cp.isGroup {
				handleID = 0
				if !fromMe {
					sender, _ := cp.sender(msg)
					if handleID, err = sms.handle(sender); err != nil {
						return res, err
					}
				}
			}
			dup, err := sms.hasMessageGUID(guid)
			if err != nil {
				return res, err
			}
			if dup {
				moved, err := sms.place(guid, placement{chatID: chatID, handleID: handleID, roomName: roomName, fromMe: fromMe})
				if err != nil {
					return res, err
				}
				rowID, have, err := sms.attachmentsOf(guid)
				if err != nil {
					return res, err
				}
				late := lateAttachments(msg.ID, have, usable)
				all := make([]string, len(have))
				for i, a := range have {
					all[i] = a.guid
				}
				for _, a := range late {
					attGUID, err := sms.freeAttachmentGUID(msg.ID, a)
					if err != nil {
						return res, err
					}
					if err := attach(a.Attachment, attGUID, rowID, fromMe, msg.Timestamp); err != nil {
						return res, err
					}
					all = append(all, attGUID)
				}
				var fixed bool
				if len(late) > 0 {
					err = sms.setBody(guid, msg.Text, all)
				} else {
					fixed, err = sms.repairBody(guid, msg.Text, all)
				}
				if err != nil {
					return res, err
				}
				switch {
				case len(late) > 0:
					res.Completed++
				case moved:
					res.Moved++
				case fixed:
					res.Repaired++
				default:
					res.Duplicates++
				}
				continue
			}
			if existing.contains(fromMe, msg.Text, msg.Timestamp) {
				res.Duplicates++
				continue
			}
			res.MissingAttachments += missing
			if msg.Text == "" && msg.Subject == "" && len(usable) == 0 {
				continue
			}
			rowID, err := sms.addMessage(newMessage{
				guid:            guid,
				chatID:          chatID,
				handleID:        handleID,
				roomName:        roomName,
				fromMe:          fromMe,
				at:              msg.Timestamp,
				text:            msg.Text,
				subject:         msg.Subject,
				ownerID:         owner,
				attachmentGUIDs: attGUIDs,
			})
			if err != nil {
				return res, err
			}
			for i, a := range usable {
				if err := attach(a, attGUIDs[i], rowID, fromMe, msg.Timestamp); err != nil {
					return res, err
				}
			}
			added++
		}
		if added > 0 {
			res.Conversations++
			res.Messages += added
			if isNew {
				res.NewChats++
			}
			logf("%s: %d messages", conv.Name, added)
		}
	}
	if res.RemovedChats, err = sms.removeEmptyGroups(rooms); err != nil {
		return res, err
	}

	if err := sms.finish(); err != nil {
		return res, err
	}
	if err := smsTx.Commit(); err != nil {
		return res, err
	}
	var integrity string
	if err := smsSQL.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		return res, fmt.Errorf("the modified Messages database failed its integrity check (%s %v); the backup was not changed", integrity, err)
	}
	if err := closeSQLite(smsSQL); err != nil {
		return res, err
	}
	digest, size, err := sha1File(workSMS)
	if err != nil {
		return res, err
	}
	if err := man.updateFile(smsDomain, smsRelativePath, size, digest); err != nil {
		return res, fmt.Errorf("update backup manifest: %w", err)
	}
	if err := manifestTx.Commit(); err != nil {
		return res, err
	}
	if err := closeSQLite(manifestDB); err != nil {
		return res, err
	}
	if opts.DryRun || (res.Messages == 0 && res.Completed == 0 && res.Repaired == 0 && res.Moved == 0 && res.RemovedChats == 0) {
		return res, nil
	}

	manifestDigest, _, err := sha1File(workManifest)
	if err != nil {
		return res, err
	}

	// Everything below changes the real backup. The originals are saved and
	// the journal written first, so an interrupted run can be rolled back.
	smsRel := filepath.ToSlash(smsStored)
	j := journal{BackupPath: backupDir, Created: now, Replaced: []string{"Manifest.db", smsRel},
		LastBackup: info.LastBackup, SMSDigest: digest,
		Written:    map[string][]byte{"Manifest.db": manifestDigest, smsRel: digest},
		Unfinished: true}
	for _, c := range copies {
		j.Added = append(j.Added, filepath.ToSlash(c.dst))
	}
	undoDir, err := saveOriginals(opts.UndoRoot, info.UDID, &j)
	if err != nil {
		return res, fmt.Errorf("save original files: %w", err)
	}
	res.UndoDir = undoDir

	for _, c := range copies {
		if err := copyFile(c.src, filepath.Join(backupDir, c.dst)); err != nil {
			return res, fmt.Errorf("copy attachment into backup: %w", err)
		}
	}
	if err := replaceFile(workSMS, filepath.Join(backupDir, smsStored)); err != nil {
		return res, err
	}
	if err := replaceFile(workManifest, filepath.Join(backupDir, "Manifest.db")); err != nil {
		return res, err
	}
	j.Unfinished = false
	return res, writeJournal(undoDir, j)
}

// copyOriginal is replaced by a test to make saving the originals fail.
var copyOriginal = copyFile

// saveOriginals creates the undo folder for one run. It is built under a
// temporary name, so a folder with a real name is always a complete one.
func saveOriginals(root, udid string, j *journal) (string, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(root, ".partial-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp) // fails harmlessly once renamed
	j.Original = map[string][]byte{}
	for _, rel := range j.Replaced {
		saved := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := copyOriginal(filepath.Join(j.BackupPath, filepath.FromSlash(rel)), saved); err != nil {
			return "", err
		}
		if j.Original[rel], _, err = sha1File(saved); err != nil {
			return "", err
		}
		syncDir(filepath.Dir(saved))
	}
	if err := writeJournal(tmp, *j); err != nil {
		return "", err
	}
	// Never reuse a name, which would overwrite an earlier run's originals;
	// names sort in the order they were made.
	base := filepath.Join(root, fmt.Sprintf("%s-%s", udid, j.Created.Format("20060102-150405")))
	dir := base
	for i := 1; fileExists(dir); i++ {
		dir = fmt.Sprintf("%s.%03d", base, i)
	}
	if err := os.Rename(tmp, dir); err != nil {
		return "", err
	}
	syncDir(root)
	return dir, nil
}

func writeJournal(dir string, j journal) error {
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, journalName+".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, journalName)); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

// syncDir makes renames in dir durable. Not every system can do this.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}

func readJournal(undoDir string) (journal, error) {
	var j journal
	data, err := os.ReadFile(filepath.Join(undoDir, journalName))
	if err != nil {
		return j, err
	}
	return j, json.Unmarshal(data, &j)
}

// backupState compares the replaced files with what the journal recorded.
// written: inject finished replacing them. ours: each is either as inject
// found it or as it left it, so restoring the originals loses nothing.
func backupState(j journal) (written, ours bool) {
	written, ours = true, true
	for _, rel := range j.Replaced {
		digest, _, err := sha1File(filepath.Join(j.BackupPath, filepath.FromSlash(rel)))
		isWritten := err == nil && bytes.Equal(digest, j.Written[rel])
		written = written && isWritten
		ours = ours && (isWritten || err == nil && bytes.Equal(digest, j.Original[rel]))
	}
	return written, ours
}

// recoverInterrupted deals with a run that was killed, or ran out of disk
// space, while writing to the backup. Left alone, the next run would find its
// messages already there and never complete the manifest. It returns the
// folder to read the backup's databases from.
func recoverInterrupted(undoDir, backupDir string, dryRun bool, logf func(string, ...any)) (string, error) {
	j, err := readJournal(undoDir)
	if err != nil || !j.Unfinished {
		return backupDir, err
	}
	switch written, ours := backupState(j); {
	case !ours:
		return backupDir, nil // a newer backup has replaced what that run wrote
	case dryRun && written:
		return backupDir, nil
	case dryRun:
		logf("An earlier run was interrupted. Writing to the backup will roll it back first.")
		return undoDir, nil
	case written:
		// Only the note that it finished is missing.
		j.Unfinished = false
		return backupDir, writeJournal(undoDir, j)
	}
	logf("An earlier run was interrupted; rolling it back first.")
	if err := Undo(undoDir); err != nil {
		return backupDir, fmt.Errorf("roll back the interrupted run: %w", err)
	}
	return backupDir, nil
}

// replaceFile swaps dst for src in one step, so dst is never left half written.
func replaceFile(src, dst string) error {
	tmp := dst + ".mv2ios-tmp"
	if err := copyFile(src, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// Undo puts a backup back the way it was before the Inject that created undoDir.
func Undo(undoDir string) error {
	j, err := readJournal(undoDir)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(j.BackupPath, "Manifest.db")); err != nil {
		return fmt.Errorf("the backup at %s is no longer there: %w", j.BackupPath, err)
	}
	changed := false
	if j.Written == nil {
		changed = newerBackup(undoDir, j)
	} else if _, ours := backupState(j); !ours {
		changed = true
	}
	if changed {
		return fmt.Errorf("the backup at %s has changed since mv2ios wrote to it, probably because a new backup "+
			"was made into it; undoing would overwrite that with older files, so nothing was changed. "+
			"The saved originals are in %s", j.BackupPath, undoDir)
	}
	// Check every saved original before putting any of them back.
	for _, rel := range j.Replaced {
		digest, _, err := sha1File(filepath.Join(undoDir, filepath.FromSlash(rel)))
		if err == nil && j.Original != nil && !bytes.Equal(digest, j.Original[rel]) {
			err = errors.New("it is damaged")
		}
		if err != nil {
			return fmt.Errorf("saved original %s in %s: %w", rel, undoDir, err)
		}
	}
	for _, rel := range j.Replaced {
		if err := replaceFile(filepath.Join(undoDir, filepath.FromSlash(rel)), filepath.Join(j.BackupPath, filepath.FromSlash(rel))); err != nil {
			return err
		}
	}
	for _, rel := range j.Replaced { // left by a run that was killed
		os.Remove(filepath.Join(j.BackupPath, filepath.FromSlash(rel)) + ".mv2ios-tmp")
	}
	for _, rel := range j.Added {
		if err := os.Remove(filepath.Join(j.BackupPath, filepath.FromSlash(rel))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.RemoveAll(undoDir)
}

// newerBackup is the check for journals from older versions, which did not
// record what inject wrote to every file: whether backup software has written
// to the folder since. A file identical to its saved original is safe to
// restore, and sms.db must otherwise be as inject left it, if that is known.
// Any other difference is inject's own only if the backup is not dated later.
func newerBackup(undoDir string, j journal) bool {
	since := j.LastBackup
	if since.IsZero() {
		since = j.Created // the oldest journals have no backup date either
	}
	for _, rel := range j.Replaced {
		digest, _, err := sha1File(filepath.Join(j.BackupPath, filepath.FromSlash(rel)))
		if err != nil {
			return true
		}
		if saved, _, err := sha1File(filepath.Join(undoDir, filepath.FromSlash(rel))); err == nil && bytes.Equal(digest, saved) {
			continue
		}
		if rel != "Manifest.db" && j.SMSDigest != nil {
			if !bytes.Equal(digest, j.SMSDigest) {
				return true
			}
			continue
		}
		if info, err := ReadInfo(j.BackupPath); err != nil || info.LastBackup.After(since) {
			return true
		}
	}
	return false
}

// LatestUndo returns the most recent undo folder for the backup at backupDir.
func LatestUndo(undoRoot, backupDir string) (string, error) {
	nothing := errors.New("nothing to undo for this backup")
	want, err := os.Stat(backupDir)
	if err != nil {
		return "", nothing
	}
	entries, _ := os.ReadDir(undoRoot)
	latest, created := "", time.Time{}
	for _, e := range entries {
		dir := filepath.Join(undoRoot, e.Name())
		j, err := readJournal(dir)
		if err != nil || strings.HasPrefix(e.Name(), ".") ||
			slices.ContainsFunc(j.Replaced, func(rel string) bool { return !fileExists(filepath.Join(dir, filepath.FromSlash(rel))) }) {
			continue // unfinished or damaged; nothing can be restored from it
		}
		if got, err := os.Stat(j.BackupPath); err != nil || !os.SameFile(want, got) {
			continue
		}
		if latest == "" || !j.Created.Before(created) {
			latest, created = dir, j.Created
		}
	}
	if latest == "" {
		return "", nothing
	}
	return latest, nil
}
