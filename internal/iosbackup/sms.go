package iosbackup

import (
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/preswifi/mv2ios/internal/archive"
)

const (
	// Messages stores dates relative to 2001-01-01 rather than 1970-01-01.
	appleEpochOffset = 978307200

	chatStyleGroup  = 43
	chatStyleDirect = 45

	serviceSMS = "SMS"

	// attachmentPlaceholder marks where an attachment sits in a message's text.
	attachmentPlaceholder = "￼"

	// Two copies of a message count as the same one when their timestamps
	// differ by no more than this. Clocks and rounding differ between phones.
	duplicateWindow = 5 * time.Second
)

// derivedGUID gives the same GUID for the same source ID on every run, so
// importing twice cannot create duplicates.
func derivedGUID(kind, sourceID string) string {
	sum := sha1.Sum([]byte("mv2ios:" + kind + ":" + sourceID))
	b := sum[:16]
	return strings.ToUpper(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]))
}

type trigger struct{ name, sql string }

// smsDB wraps the Messages database from a backup.
type smsDB struct {
	tx       *sql.Tx
	columns  map[string]map[string]bool
	triggers []trigger

	// Conventions copied from what is already in the database, so imported
	// rows look like the ones this iOS version writes itself.
	nanoseconds bool
	guidPrefix  string
	country     any
	account     any
	accountGUID any
	accountID   any
	login       any

	handles map[string]int64
	groups  map[string]groupChat
	// membersByStyle caches chat members for Verify, which never writes.
	membersByStyle map[int]map[int64][]string
}

type groupChat struct {
	id       int64
	roomName string
}

func (s *smsDB) loadColumns(table string) error {
	rows, err := s.tx.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		cols[name] = true
	}
	if len(cols) == 0 {
		return fmt.Errorf("the Messages database has no %q table", table)
	}
	s.columns[table] = cols
	return rows.Err()
}

func openSMS(tx *sql.Tx) (*smsDB, error) {
	s := &smsDB{
		tx:          tx,
		columns:     map[string]map[string]bool{},
		nanoseconds: true,
		guidPrefix:  serviceSMS,
		country:     "us",
		handles:     map[string]int64{},
		groups:      map[string]groupChat{},
	}
	for _, table := range []string{"handle", "chat", "message", "attachment", "chat_handle_join", "chat_message_join", "message_attachment_join"} {
		if err := s.loadColumns(table); err != nil {
			return nil, err
		}
	}

	var maxDate sql.NullInt64
	if err := tx.QueryRow(`SELECT MAX(date) FROM message`).Scan(&maxDate); err != nil {
		return nil, err
	}
	// Old iOS versions stored whole seconds; a seconds value this large would be year 33000.
	if maxDate.Valid && maxDate.Int64 > 0 && maxDate.Int64 < 1e12 {
		s.nanoseconds = false
	}
	var anyStyle int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM chat WHERE guid LIKE 'any;%'`).Scan(&anyStyle); err != nil {
		return nil, err
	}
	if anyStyle > 0 {
		s.guidPrefix = "any"
	}
	// Each of these is optional: an empty database simply has nothing to copy.
	_ = tx.QueryRow(`SELECT country FROM handle WHERE country IS NOT NULL GROUP BY country ORDER BY COUNT(*) DESC LIMIT 1`).Scan(&s.country)
	_ = tx.QueryRow(`SELECT account, account_guid FROM message WHERE service = ? AND account IS NOT NULL ORDER BY date DESC LIMIT 1`, serviceSMS).Scan(&s.account, &s.accountGUID)
	_ = tx.QueryRow(`SELECT account_id, account_login FROM chat WHERE service_name = ? AND account_id IS NOT NULL ORDER BY ROWID DESC LIMIT 1`, serviceSMS).Scan(&s.accountID, &s.login)

	if err := s.loadGroups(); err != nil {
		return nil, err
	}
	return s, s.dropTriggers()
}

// dropTriggers removes the database's triggers for the duration of the
// import. Several of them call functions that only exist inside iOS, so any
// statement that fires them fails here. finish puts them back unchanged.
func (s *smsDB) dropTriggers() error {
	rows, err := s.tx.Query(`SELECT name, sql FROM sqlite_master WHERE type = 'trigger' AND sql IS NOT NULL`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var t trigger
		if err := rows.Scan(&t.name, &t.sql); err != nil {
			rows.Close()
			return err
		}
		s.triggers = append(s.triggers, t)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, t := range s.triggers {
		if _, err := s.tx.Exec(`DROP TRIGGER "` + strings.ReplaceAll(t.name, `"`, `""`) + `"`); err != nil {
			return err
		}
	}
	return nil
}

func (s *smsDB) finish() error {
	for _, t := range s.triggers {
		if _, err := s.tx.Exec(t.sql); err != nil {
			return fmt.Errorf("restore trigger %s: %w", t.name, err)
		}
	}
	return nil
}

// insert writes a row, silently leaving out columns this iOS version lacks.
func (s *smsDB) insert(table string, values map[string]any) (int64, error) {
	var cols []string
	for col := range values {
		if s.columns[table][col] {
			cols = append(cols, col)
		}
	}
	sort.Strings(cols)
	args := make([]any, len(cols))
	for i, col := range cols {
		args[i] = values[col]
		// The schema uses integer flags; do not rely on the driver's bool mapping.
		if b, ok := args[i].(bool); ok {
			args[i] = 0
			if b {
				args[i] = 1
			}
		}
	}
	query := fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`, table, strings.Join(cols, ", "),
		strings.TrimSuffix(strings.Repeat("?, ", len(cols)), ", "))
	res, err := s.tx.Exec(query, args...)
	if err != nil {
		return 0, fmt.Errorf("insert into %s: %w", table, err)
	}
	return res.LastInsertId()
}

func (s *smsDB) date(t time.Time) int64 {
	if s.nanoseconds {
		return t.UnixNano() - appleEpochOffset*int64(time.Second)
	}
	return t.Unix() - appleEpochOffset
}

func (s *smsDB) fromDate(d int64) time.Time {
	if s.nanoseconds {
		return time.Unix(appleEpochOffset, d)
	}
	return time.Unix(appleEpochOffset+d, 0)
}

func (s *smsDB) handle(id string) (int64, error) {
	if rowID, ok := s.handles[id]; ok {
		return rowID, nil
	}
	var rowID int64
	err := s.tx.QueryRow(`SELECT ROWID FROM handle WHERE id = ? AND service = ?`, id, serviceSMS).Scan(&rowID)
	if errors.Is(err, sql.ErrNoRows) {
		rowID, err = s.insert("handle", map[string]any{
			"id":                 id,
			"country":            s.country,
			"service":            serviceSMS,
			"uncanonicalized_id": id,
		})
	}
	if err != nil {
		return 0, err
	}
	s.handles[id] = rowID
	return rowID, nil
}

func groupKey(ids []string) string {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	return strings.Join(sorted, "\n")
}

// loadGroups indexes existing text-message group chats by their member list,
// so history is merged into a group that is already on the phone.
func (s *smsDB) loadGroups() error {
	rows, err := s.tx.Query(`
		SELECT c.ROWID, COALESCE(c.room_name, c.chat_identifier), h.id
		FROM chat c
		JOIN chat_handle_join j ON j.chat_id = c.ROWID
		JOIN handle h ON h.ROWID = j.handle_id
		WHERE c.style = ? AND c.service_name != 'iMessage'
		ORDER BY c.ROWID`, chatStyleGroup)
	if err != nil {
		return err
	}
	defer rows.Close()
	members := map[int64][]string{}
	rooms := map[int64]string{}
	var order []int64
	for rows.Next() {
		var chatID int64
		var room, member string
		if err := rows.Scan(&chatID, &room, &member); err != nil {
			return err
		}
		if _, ok := rooms[chatID]; !ok {
			order = append(order, chatID)
		}
		rooms[chatID] = room
		members[chatID] = append(members[chatID], member)
	}
	for _, chatID := range order {
		s.groups[groupKey(members[chatID])] = groupChat{id: chatID, roomName: rooms[chatID]}
	}
	return rows.Err()
}

func (s *smsDB) newChat(values map[string]any) (int64, error) {
	base := map[string]any{
		"state":            3,
		"account_id":       s.accountID,
		"account_login":    s.login,
		"service_name":     serviceSMS,
		"is_archived":      0,
		"is_filtered":      0,
		"successful_query": 1,
	}
	for k, v := range values {
		base[k] = v
	}
	return s.insert("chat", base)
}

func (s *smsDB) joinHandle(chatID, handleID int64) error {
	_, err := s.insert("chat_handle_join", map[string]any{"chat_id": chatID, "handle_id": handleID})
	return err
}

// directChat finds or creates the one-to-one chat with a contact.
func (s *smsDB) directChat(contact string) (chatID, handleID int64, isNew bool, err error) {
	if handleID, err = s.handle(contact); err != nil {
		return
	}
	guid := s.guidPrefix + ";-;" + contact
	err = s.tx.QueryRow(`SELECT ROWID FROM chat WHERE guid = ?`, guid).Scan(&chatID)
	if !errors.Is(err, sql.ErrNoRows) {
		return
	}
	chatID, err = s.newChat(map[string]any{
		"guid":            guid,
		"style":           chatStyleDirect,
		"chat_identifier": contact,
	})
	if err == nil {
		isNew = true
		err = s.joinHandle(chatID, handleID)
	}
	return
}

// groupRoom is the room name mv2ios gives the group chat it creates for a
// source conversation. Group identifiers are "chat" followed by a long
// number; deriving it from the conversation lets a second import find the
// same chat.
func groupRoom(sourceID string) string {
	sum := sha1.Sum([]byte("mv2ios:group:" + sourceID))
	var n uint64
	for _, b := range sum[:8] {
		n = n<<8 | uint64(b)
	}
	return fmt.Sprintf("chat%018d", n%1e18)
}

// groupChatFor finds or creates the group chat with exactly these members.
func (s *smsDB) groupChatFor(sourceID, displayName string, members []string) (chat groupChat, isNew bool, err error) {
	key := groupKey(members)
	if existing, ok := s.groups[key]; ok {
		return existing, false, nil
	}
	room := groupRoom(sourceID)
	guid := s.guidPrefix + ";+;" + room
	err = s.tx.QueryRow(`SELECT ROWID FROM chat WHERE guid = ?`, guid).Scan(&chat.id)
	chat.roomName = room
	if err == nil {
		// mv2ios made this chat in an earlier run, possibly with the wrong
		// members (older versions counted the owner as one); set them again.
		if _, err = s.tx.Exec(`DELETE FROM chat_handle_join WHERE chat_id = ?`, chat.id); err != nil {
			return
		}
		for _, member := range members {
			var handleID int64
			if handleID, err = s.handle(member); err != nil {
				return
			}
			if err = s.joinHandle(chat.id, handleID); err != nil {
				return
			}
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		isNew = true
		values := map[string]any{
			"guid":            guid,
			"style":           chatStyleGroup,
			"chat_identifier": room,
			"room_name":       room,
			"group_id":        derivedGUID("group", sourceID),
		}
		if displayName != "" {
			values["display_name"] = displayName
		}
		if chat.id, err = s.newChat(values); err != nil {
			return
		}
		for _, member := range members {
			var handleID int64
			if handleID, err = s.handle(member); err != nil {
				return
			}
			if err = s.joinHandle(chat.id, handleID); err != nil {
				return
			}
		}
	}
	if err == nil {
		s.groups[key] = chat
	}
	return
}

// existingIndex records what a chat already holds, to spot messages that
// "Move to iOS" (or an earlier run) has already brought across.
type existingIndex map[string][]time.Time

func comparableText(text string) string {
	return strings.TrimSpace(strings.ReplaceAll(text, attachmentPlaceholder, ""))
}

func indexKey(fromMe bool, text string) string {
	return fmt.Sprintf("%t|%s", fromMe, comparableText(text))
}

func (s *smsDB) existingMessages(chatID int64) (existingIndex, error) {
	rows, err := s.tx.Query(`
		SELECT m.is_from_me, m.date, COALESCE(m.text, '')
		FROM message m JOIN chat_message_join j ON j.message_id = m.ROWID
		WHERE j.chat_id = ?`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	idx := existingIndex{}
	for rows.Next() {
		var fromMe bool
		var date int64
		var text string
		if err := rows.Scan(&fromMe, &date, &text); err != nil {
			return nil, err
		}
		key := indexKey(fromMe, text)
		idx[key] = append(idx[key], s.fromDate(date))
	}
	return idx, rows.Err()
}

func (idx existingIndex) contains(fromMe bool, text string, at time.Time) bool {
	for _, t := range idx[indexKey(fromMe, text)] {
		if d := t.Sub(at); d >= -duplicateWindow && d <= duplicateWindow {
			return true
		}
	}
	return false
}

func (s *smsDB) hasMessageGUID(guid string) (bool, error) {
	var n int
	err := s.tx.QueryRow(`SELECT COUNT(*) FROM message WHERE guid = ?`, guid).Scan(&n)
	return n > 0, err
}

func partCount(text string, attachmentGUIDs []string) int {
	n := len(attachmentGUIDs)
	if text != "" {
		n++
	}
	return n
}

// repairBody fills in attributedBody on a message an earlier version of
// mv2ios imported without one; those show as empty bubbles on the phone.
// It reports whether the row needed fixing.
func (s *smsDB) repairBody(guid, text string, attachmentGUIDs []string) (bool, error) {
	if !s.columns["message"]["attributedBody"] {
		return false, nil
	}
	set := `attributedBody = ?`
	args := []any{attributedBody(text, attachmentGUIDs)}
	if s.columns["message"]["part_count"] {
		set += `, part_count = ?`
		args = append(args, partCount(text, attachmentGUIDs))
	}
	args = append(args, guid)
	res, err := s.tx.Exec(`UPDATE message SET `+set+` WHERE guid = ? AND attributedBody IS NULL`, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

type oldAttachment struct {
	guid, name string
	size       int64
}

// attachmentsOf returns a message's row and its attachments in order.
func (s *smsDB) attachmentsOf(guid string) (rowID int64, out []oldAttachment, err error) {
	if err := s.tx.QueryRow(`SELECT ROWID FROM message WHERE guid = ?`, guid).Scan(&rowID); err != nil {
		return 0, nil, err
	}
	rows, err := s.tx.Query(`
		SELECT a.guid, COALESCE(a.transfer_name, ''), COALESCE(a.total_bytes, 0) FROM attachment a
		JOIN message_attachment_join j ON j.attachment_id = a.ROWID
		WHERE j.message_id = ? ORDER BY a.ROWID`, rowID)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a oldAttachment
		if err := rows.Scan(&a.guid, &a.name, &a.size); err != nil {
			return 0, nil, err
		}
		out = append(out, a)
	}
	return rowID, out, rows.Err()
}

type lateAttachment struct {
	archive.Attachment
	index int
}

// lateAttachments picks the usable attachments a message does not have yet.
// It never picks more than the difference in number, so that a preview
// replaced by its original since the import is not added a second time.
func lateAttachments(messageID string, have []oldAttachment, usable []archive.Attachment) []lateAttachment {
	want := len(usable) - len(have)
	if want <= 0 {
		return nil
	}
	taken := make([]bool, len(usable))
	// Match by name and size first, then by name alone.
	matched := make([]bool, len(have))
	for _, sameSize := range []bool{true, false} {
		for i, h := range have {
			for k, a := range usable {
				if !matched[i] && !taken[k] && attachmentName(a) == h.name && (!sameSize || a.Size == h.size) {
					matched[i], taken[k] = true, true
				}
			}
		}
	}
	var out []lateAttachment
	for k, a := range usable {
		if !taken[k] && len(out) < want {
			out = append(out, lateAttachment{a, k})
		}
	}
	return out
}

// freeAttachmentGUID derives a GUID no attachment in the database has yet.
func (s *smsDB) freeAttachmentGUID(messageID string, a lateAttachment) (string, error) {
	for k := a.index; ; k++ {
		guid := derivedGUID("attachment", fmt.Sprintf("%s#%d", messageID, k))
		var n int
		if err := s.tx.QueryRow(`SELECT COUNT(*) FROM attachment WHERE guid = ?`, guid).Scan(&n); err != nil || n == 0 {
			return guid, err
		}
	}
}

// setBody rewrites a message's text for a new set of attachments.
func (s *smsDB) setBody(guid, text string, attachmentGUIDs []string) error {
	values := map[string]any{
		"text":                  strings.Repeat(attachmentPlaceholder, len(attachmentGUIDs)) + text,
		"attributedBody":        attributedBody(text, attachmentGUIDs),
		"part_count":            partCount(text, attachmentGUIDs),
		"cache_has_attachments": true,
	}
	for column, v := range values {
		if !s.columns["message"][column] {
			continue
		}
		if _, err := s.tx.Exec(`UPDATE message SET `+column+` = ? WHERE guid = ?`, v, guid); err != nil {
			return err
		}
	}
	return nil
}

type newMessage struct {
	guid     string
	chatID   int64
	handleID int64 // 0 for the owner's own messages in a group
	roomName string
	fromMe   bool
	at       time.Time
	text     string
	subject  string
	ownerID  string
	// attachmentGUIDs are known before the row is written because the text
	// carries one placeholder for each, linked to the attachment by GUID.
	attachmentGUIDs []string
}

// directionValues are the columns that differ between sent and received messages.
func directionValues(fromMe bool, date int64) map[string]any {
	if fromMe {
		return map[string]any{"is_sent": 1, "is_delivered": 1, "date_delivered": date, "is_read": 0, "date_read": 0}
	}
	// Imported history is marked read; otherwise the phone would show
	// every old message as new.
	return map[string]any{"is_sent": 0, "is_delivered": 0, "date_delivered": 0, "is_read": 1, "date_read": date}
}

// placement is where a message belongs: its chat, and who sent it.
type placement struct {
	chatID   int64
	handleID int64
	roomName string
	fromMe   bool
}

// place moves a message imported by an earlier run to where it belongs, if
// it is somewhere else. Older versions put the owner's own messages in as
// received ones, and some one-to-one chats into made-up groups.
func (s *smsDB) place(guid string, want placement) (bool, error) {
	var rowID, handleID, date int64
	var fromMe bool
	var chatID sql.NullInt64
	err := s.tx.QueryRow(`
		SELECT m.ROWID, m.handle_id, m.is_from_me, m.date,
			(SELECT chat_id FROM chat_message_join WHERE message_id = m.ROWID ORDER BY chat_id LIMIT 1)
		FROM message m WHERE m.guid = ?`, guid).Scan(&rowID, &handleID, &fromMe, &date, &chatID)
	if err != nil {
		return false, err
	}
	if chatID.Int64 == want.chatID && handleID == want.handleID && fromMe == want.fromMe {
		return false, nil
	}
	values := directionValues(want.fromMe, date)
	values["handle_id"] = want.handleID
	values["is_from_me"] = want.fromMe
	values["cache_roomnames"] = nil
	if want.roomName != "" {
		values["cache_roomnames"] = want.roomName
	}
	var cols []string
	for col := range values {
		if s.columns["message"][col] {
			cols = append(cols, col)
		}
	}
	sort.Strings(cols)
	sets := make([]string, len(cols))
	args := make([]any, len(cols), len(cols)+1)
	for i, col := range cols {
		sets[i] = col + " = ?"
		args[i] = values[col]
		if b, ok := args[i].(bool); ok {
			args[i] = boolInt(b)
		}
	}
	if _, err := s.tx.Exec(`UPDATE message SET `+strings.Join(sets, ", ")+` WHERE ROWID = ?`, append(args, rowID)...); err != nil {
		return false, err
	}
	if _, err := s.tx.Exec(`DELETE FROM chat_message_join WHERE message_id = ?`, rowID); err != nil {
		return false, err
	}
	if _, err := s.insert("chat_message_join", map[string]any{"chat_id": want.chatID, "message_id": rowID, "message_date": date}); err != nil {
		return false, err
	}
	_, err = s.tx.Exec(`UPDATE attachment SET is_outgoing = ? WHERE ROWID IN (SELECT attachment_id FROM message_attachment_join WHERE message_id = ?)`, boolInt(want.fromMe), rowID)
	return true, err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// removeEmptyGroups deletes group chats an earlier mv2ios run created that
// no longer hold any messages, such as the made-up groups of two that are
// really one-to-one chats.
func (s *smsDB) removeEmptyGroups(rooms []string) (int, error) {
	removed := 0
	for _, room := range rooms {
		var chatID int64
		err := s.tx.QueryRow(`
			SELECT c.ROWID FROM chat c
			WHERE c.room_name = ? AND c.style = ?
			AND NOT EXISTS (SELECT 1 FROM chat_message_join j WHERE j.chat_id = c.ROWID)`, room, chatStyleGroup).Scan(&chatID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return removed, err
		}
		if _, err := s.tx.Exec(`DELETE FROM chat_handle_join WHERE chat_id = ?`, chatID); err != nil {
			return removed, err
		}
		if _, err := s.tx.Exec(`DELETE FROM chat WHERE ROWID = ?`, chatID); err != nil {
			return removed, err
		}
		for key, g := range s.groups {
			if g.id == chatID {
				delete(s.groups, key)
			}
		}
		removed++
	}
	return removed, nil
}

func (s *smsDB) addMessage(m newMessage) (int64, error) {
	date := s.date(m.at)
	values := map[string]any{
		"guid":                  m.guid,
		"text":                  strings.Repeat(attachmentPlaceholder, len(m.attachmentGUIDs)) + m.text,
		"attributedBody":        attributedBody(m.text, m.attachmentGUIDs),
		"part_count":            partCount(m.text, m.attachmentGUIDs),
		"handle_id":             m.handleID,
		"service":               serviceSMS,
		"account":               s.account,
		"account_guid":          s.accountGUID,
		"date":                  date,
		"is_finished":           1,
		"is_from_me":            m.fromMe,
		"cache_has_attachments": len(m.attachmentGUIDs) > 0,
	}
	if m.subject != "" {
		values["subject"] = m.subject
	}
	if m.roomName != "" {
		values["cache_roomnames"] = m.roomName
	}
	if m.ownerID != "" {
		values["destination_caller_id"] = m.ownerID
	}
	for k, v := range directionValues(m.fromMe, date) {
		values[k] = v
	}
	rowID, err := s.insert("message", values)
	if err != nil {
		return 0, err
	}
	_, err = s.insert("chat_message_join", map[string]any{"chat_id": m.chatID, "message_id": rowID, "message_date": date})
	return rowID, err
}

type newAttachment struct {
	guid      string
	messageID int64
	// devicePath is where the file lives on the phone, relative to the home folder.
	devicePath string
	name       string
	mimeType   string
	size       int64
	outgoing   bool
	at         time.Time
}

func (s *smsDB) addAttachment(a newAttachment) error {
	rowID, err := s.insert("attachment", map[string]any{
		"guid":          a.guid,
		"original_guid": a.guid,
		// Unlike message dates, this one is always whole seconds.
		"created_date":    a.at.Unix() - appleEpochOffset,
		"start_date":      0,
		"filename":        "~/" + a.devicePath,
		"uti":             utiFor(a.mimeType, a.name),
		"mime_type":       a.mimeType,
		"transfer_state":  5,
		"is_outgoing":     a.outgoing,
		"transfer_name":   a.name,
		"total_bytes":     a.size,
		"is_sticker":      0,
		"hide_attachment": 0,
	})
	if err != nil {
		return err
	}
	_, err = s.insert("message_attachment_join", map[string]any{"message_id": a.messageID, "attachment_id": rowID})
	return err
}

var utiByMime = map[string]string{
	"image/jpeg":      "public.jpeg",
	"image/jpg":       "public.jpeg",
	"image/png":       "public.png",
	"image/gif":       "com.compuserve.gif",
	"image/heic":      "public.heic",
	"image/webp":      "org.webmproject.webp",
	"image/bmp":       "com.microsoft.bmp",
	"video/mp4":       "public.mpeg-4",
	"video/quicktime": "com.apple.quicktime-movie",
	"video/3gpp":      "public.3gpp",
	"video/3gpp2":     "public.3gpp2",
	"audio/mpeg":      "public.mp3",
	"audio/mp3":       "public.mp3",
	"audio/mp4":       "public.mpeg-4-audio",
	"audio/aac":       "public.aac-audio",
	"audio/amr":       "org.3gpp.adaptive-multi-rate-audio",
	"text/vcard":      "public.vcard",
	"text/x-vcard":    "public.vcard",
	"text/plain":      "public.plain-text",
	"application/pdf": "com.adobe.pdf",
}

func utiFor(mimeType, name string) string {
	if uti, ok := utiByMime[strings.ToLower(mimeType)]; ok {
		return uti
	}
	switch class, _, _ := strings.Cut(mimeType, "/"); class {
	case "image":
		return "public.image"
	case "video":
		return "public.movie"
	case "audio":
		return "public.audio"
	}
	return "public.data"
}
