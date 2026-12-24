// Package testfixture builds a made-up iPhone backup and export archive for
// tests. Nothing outside tests imports it.
package testfixture

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"howett.net/plist"
	_ "modernc.org/sqlite"

	"github.com/preswifi/mv2ios/internal/archive"
)

const (
	UDID = "00008030-TESTDEVICE"
	// sha1("HomeDomain-Library/SMS/sms.db"), the name sms.db is stored under.
	SMSFile = "3d/3d0d7e5fb2ce288813306e4d4636395e047a3d28"
)

// First is the time of the one message already on the phone.
var First = time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)

// A cut-down copy of the real Messages schema. The trigger calls a function
// that only exists on iOS, like several triggers in the real database do.
const schema = `
CREATE TABLE handle (ROWID INTEGER PRIMARY KEY AUTOINCREMENT UNIQUE, id TEXT NOT NULL, country TEXT, service TEXT NOT NULL, uncanonicalized_id TEXT, person_centric_id TEXT, UNIQUE (id, service));
CREATE TABLE chat (ROWID INTEGER PRIMARY KEY AUTOINCREMENT, guid TEXT UNIQUE NOT NULL, style INTEGER, state INTEGER, account_id TEXT, properties BLOB, chat_identifier TEXT, service_name TEXT, room_name TEXT, account_login TEXT, is_archived INTEGER DEFAULT 0, last_addressed_handle TEXT, display_name TEXT, group_id TEXT, is_filtered INTEGER DEFAULT 0, successful_query INTEGER);
CREATE TABLE message (ROWID INTEGER PRIMARY KEY AUTOINCREMENT, guid TEXT UNIQUE NOT NULL, text TEXT, handle_id INTEGER DEFAULT 0, subject TEXT, attributedBody BLOB, service TEXT, account TEXT, account_guid TEXT, date INTEGER, date_read INTEGER, date_delivered INTEGER, is_delivered INTEGER DEFAULT 0, is_finished INTEGER DEFAULT 0, is_from_me INTEGER DEFAULT 0, is_read INTEGER DEFAULT 0, is_sent INTEGER DEFAULT 0, cache_has_attachments INTEGER DEFAULT 0, cache_roomnames TEXT, destination_caller_id TEXT, part_count INTEGER);
CREATE TABLE attachment (ROWID INTEGER PRIMARY KEY AUTOINCREMENT, guid TEXT UNIQUE NOT NULL, created_date INTEGER DEFAULT 0, start_date INTEGER DEFAULT 0, filename TEXT, uti TEXT, mime_type TEXT, transfer_state INTEGER DEFAULT 0, is_outgoing INTEGER DEFAULT 0, transfer_name TEXT, total_bytes INTEGER DEFAULT 0, is_sticker INTEGER DEFAULT 0, hide_attachment INTEGER DEFAULT 0, original_guid TEXT UNIQUE NOT NULL);
CREATE TABLE chat_handle_join (chat_id INTEGER, handle_id INTEGER, UNIQUE(chat_id, handle_id));
CREATE TABLE chat_message_join (chat_id INTEGER, message_id INTEGER, message_date INTEGER DEFAULT 0, PRIMARY KEY (chat_id, message_id));
CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER, UNIQUE(message_id, attachment_id));
CREATE TRIGGER after_insert_on_message_attachment_join AFTER INSERT ON message_attachment_join BEGIN SELECT ios_only_function(NEW.message_id); END;
`

func write(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func writePlist(path string, v any) error {
	data, err := plist.Marshal(v, plist.XMLFormat)
	if err != nil {
		return err
	}
	return write(path, data)
}

func execAll(path string, run func(db *sql.DB) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	return run(db)
}

// Info writes a backup's Info.plist, as backup software does on every backup.
func Info(dir string, lastBackup time.Time) error {
	return writePlist(filepath.Join(dir, "Info.plist"), map[string]any{
		"Device Name": "Test iPhone 📱", "Product Version": "18.0", "Last Backup Date": lastBackup})
}

// Backup writes a backup holding one chat with one message into parent and
// returns its folder.
func Backup(parent string) (string, error) {
	dir := filepath.Join(parent, UDID)
	if err := Info(dir, First); err != nil {
		return "", err
	}
	for name, v := range map[string]map[string]any{
		"Manifest.plist": {"IsEncrypted": false},
		"Status.plist":   {"BackupState": "new", "IsFullBackup": true, "SnapshotState": "finished"},
	} {
		if err := writePlist(filepath.Join(dir, name), v); err != nil {
			return "", err
		}
	}
	date := First.UnixNano() - 978307200*int64(time.Second)
	err := execAll(filepath.Join(dir, filepath.FromSlash(SMSFile)), func(db *sql.DB) error {
		_, err := db.Exec(schema + `
			INSERT INTO handle (id, country, service) VALUES ('+15550001111', 'us', 'SMS');
			INSERT INTO chat (guid, style, chat_identifier, service_name) VALUES ('SMS;-;+15550001111', 45, '+15550001111', 'SMS');
			INSERT INTO chat_handle_join VALUES (1, 1);` + fmt.Sprintf(`
			INSERT INTO message (guid, text, handle_id, service, date) VALUES ('EXISTING', 'hello', 1, 'SMS', %d);
			INSERT INTO chat_message_join VALUES (1, 1, %d);`, date, date))
		return err
	})
	if err != nil {
		return "", err
	}
	st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(SMSFile)))
	if err != nil {
		return "", err
	}
	record, err := plist.Marshal(map[string]any{
		"$version": 100000, "$archiver": "NSKeyedArchiver", "$top": map[string]any{"root": plist.UID(1)},
		"$objects": []any{"$null",
			map[string]any{"$class": plist.UID(3), "RelativePath": plist.UID(2), "Size": int(st.Size()), "Mode": 33188,
				"InodeNumber": 5, "UserID": 501, "GroupID": 501, "LastModified": 1700000000,
				"Birth": 1700000000, "LastStatusChange": 1700000000, "ProtectionClass": 3, "Flags": 0},
			"Library/SMS/sms.db",
			map[string]any{"$classname": "MBFile", "$classes": []any{"MBFile", "NSObject"}}},
	}, plist.BinaryFormat)
	if err != nil {
		return "", err
	}
	return dir, execAll(filepath.Join(dir, "Manifest.db"), func(db *sql.DB) error {
		if _, err := db.Exec(`CREATE TABLE Files (fileID TEXT PRIMARY KEY, domain TEXT, relativePath TEXT, flags INTEGER, file BLOB)`); err != nil {
			return err
		}
		_, err := db.Exec(`INSERT INTO Files VALUES (?, 'HomeDomain', 'Library/SMS/sms.db', 1, ?)`, filepath.Base(SMSFile), record)
		return err
	})
}

// Archive writes an export to dir: a one-to-one RCS chat, a group chat with
// the owner listed three times, emoji and other non-ASCII text, attachments,
// an empty conversation and a conversation of big messages.
func Archive(dir string, big int) error {
	me := archive.Participant{ID: "me", Number: "+15559990000", Name: "Owner", IsMe: true}
	me2 := archive.Participant{ID: "me2", Number: "(555) 999-0000", Name: "Owner"}
	me3 := archive.Participant{ID: "me3", Number: "owner.old@example.com", Name: "Owner"}
	alice := archive.Participant{ID: "a", Number: "(555) 000-1111", Name: "Alice Smith"}
	bob := archive.Participant{ID: "b", Number: "+15550002222", Name: "Bøb Jönes"}
	dana := archive.Participant{ID: "d", Number: "+15550003333", Name: "Dana"}
	at := func(d time.Duration) time.Time { return First.Add(d) }
	msg := func(id string, d time.Duration, from, text string, atts ...archive.Attachment) archive.Message {
		return archive.Message{ID: id, Timestamp: at(d), SenderID: from, FromMe: from == "me",
			Text: text, Protocol: archive.ProtocolRCS, Attachments: atts}
	}
	att := func(path, name, mime string) archive.Attachment {
		return archive.Attachment{Path: path, Name: name, MimeType: mime}
	}
	for _, p := range []string{"media/c1/m3-0.jpg", "media/c2/g3-0.mp4", "media/c2/g3-1.vcf"} {
		if err := write(filepath.Join(dir, filepath.FromSlash(p)), []byte("contents of "+p)); err != nil {
			return err
		}
	}
	long := strings.Repeat("長い message 🎉 ", 4000)
	convs := []*archive.Conversation{
		{ID: "c1", Name: "Alice Smith", Protocol: archive.ProtocolRCS, Participants: []archive.Participant{me, alice},
			Messages: []archive.Message{
				msg("m1", 2*time.Second, "a", "hello"), // already on the phone
				msg("m2", time.Minute, "me", "hi over RCS 👋🏽"),
				msg("m3", 2*time.Minute, "a", "", att("media/c1/m3-0.jpg", "IMG_1.jpg", "image/jpeg"),
					archive.Attachment{Name: "lost.jpg", Error: "download failed"}),
				msg("m4", 3*time.Minute, "a", long),
			}},
		{ID: "c2", Name: "Camping ⛺ trip", IsGroup: true, Protocol: archive.ProtocolRCS,
			Participants: []archive.Participant{me, alice, bob, me2, me3},
			Messages: []archive.Message{
				msg("g1", time.Hour, "b", "who is bringing the tent? Ünïcødé"),
				msg("g2", 2*time.Hour, "me", "me"),
				msg("g3", 3*time.Hour, "a", "video and contact",
					att("media/c2/g3-0.mp4", "clip.mp4", "video/mp4"), att("media/c2/g3-1.vcf", "Bøb.vcf", "text/vcard")),
				msg("g4", 4*time.Hour, "me2", "from my other entry"),
				msg("g5", 5*time.Hour, "me3", "from my old email"),
			}},
		{ID: "c3", Name: "Dana", Protocol: archive.ProtocolSMS, Participants: []archive.Participant{me, dana}},
	}
	huge := &archive.Conversation{ID: "c4", Name: "Dana big", Protocol: archive.ProtocolSMS,
		Participants: []archive.Participant{me, dana}}
	for i := range big {
		from := "d"
		if i%3 == 0 {
			from = "me"
		}
		huge.Messages = append(huge.Messages, msg(fmt.Sprintf("big%d", i), time.Duration(i)*time.Minute, from, fmt.Sprintf("message %d", i)))
	}
	if big > 0 {
		convs = append(convs, huge)
	}
	for _, c := range convs {
		if err := archive.WriteConversation(dir, c); err != nil {
			return err
		}
	}
	return nil
}
