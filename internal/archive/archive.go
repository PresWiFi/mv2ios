// Package archive defines the neutral on-disk format that sits between the
// Android extractor and the iOS injector.
//
// Layout of an archive directory:
//
//	conversations/<id>.json   one Conversation per file
//	media/<conversation id>/  attachment files referenced by Attachment.Path
package archive

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	ProtocolSMS = "sms"
	ProtocolMMS = "mms"
	ProtocolRCS = "rcs"
)

type Participant struct {
	ID     string `json:"id"`
	Number string `json:"number"`
	Name   string `json:"name,omitempty"`
	IsMe   bool   `json:"is_me,omitempty"`
}

type Attachment struct {
	// Path is relative to the archive directory and uses forward slashes.
	// It is empty when the download failed; Error then says why.
	Path     string `json:"path,omitempty"`
	Name     string `json:"name,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Size     int64  `json:"size,omitempty"`
	// Thumbnail means only a small preview could be saved, not the original.
	Thumbnail bool   `json:"thumbnail,omitempty"`
	Error     string `json:"error,omitempty"`
}

type Reaction struct {
	Emoji          string   `json:"emoji"`
	ParticipantIDs []string `json:"participant_ids"`
}

type Message struct {
	ID          string       `json:"id"`
	Timestamp   time.Time    `json:"timestamp"`
	SenderID    string       `json:"sender_id,omitempty"`
	FromMe      bool         `json:"from_me,omitempty"`
	Protocol    string       `json:"protocol"`
	Text        string       `json:"text,omitempty"`
	Subject     string       `json:"subject,omitempty"`
	Attachments []Attachment `json:"attachments,omitempty"`
	Reactions   []Reaction   `json:"reactions,omitempty"`
}

type Conversation struct {
	ID           string        `json:"id"`
	Name         string        `json:"name,omitempty"`
	IsGroup      bool          `json:"is_group,omitempty"`
	Protocol     string        `json:"protocol"`
	Participants []Participant `json:"participants"`
	// Partial means the oldest messages may be missing.
	Partial bool `json:"partial,omitempty"`
	// Messages are sorted oldest first.
	Messages []Message `json:"messages"`
}

// Others returns the participants that are not the phone's owner.
func (c *Conversation) Others() []Participant {
	var out []Participant
	for _, p := range c.Participants {
		if !p.IsMe {
			out = append(out, p)
		}
	}
	return out
}

func (c *Conversation) Participant(id string) (Participant, bool) {
	for _, p := range c.Participants {
		if p.ID == id {
			return p, true
		}
	}
	return Participant{}, false
}

// SafeName turns an arbitrary ID into something usable as a file name.
func SafeName(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		}
		return '_'
	}, s)
}

func conversationPath(dir, id string) string {
	return filepath.Join(dir, "conversations", SafeName(id)+".json")
}

func WriteConversation(dir string, c *Conversation) error {
	sort.SliceStable(c.Messages, func(i, j int) bool {
		return c.Messages[i].Timestamp.Before(c.Messages[j].Timestamp)
	})
	path := conversationPath(dir, c.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	// Write to a temp file first so an interrupted export never leaves a
	// truncated conversation that a resumed run would treat as complete.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadConversation returns a saved conversation.
func ReadConversation(dir, id string) (*Conversation, error) {
	data, err := os.ReadFile(conversationPath(dir, id))
	if err != nil {
		return nil, err
	}
	var c Conversation
	return &c, json.Unmarshal(data, &c)
}

func (c *Conversation) anyAttachment(match func(Attachment) bool) bool {
	for _, m := range c.Messages {
		if slices.ContainsFunc(m.Attachments, match) {
			return true
		}
	}
	return false
}

// HasPreviews reports whether some attachments were saved only as previews.
func (c *Conversation) HasPreviews() bool {
	return c.anyAttachment(func(a Attachment) bool { return a.Thumbnail })
}

// Incomplete reports whether a later export should fetch this again: messages
// may be missing, or an attachment failed to download.
func (c *Conversation) Incomplete() bool {
	return c.Partial || c.anyAttachment(func(a Attachment) bool { return a.Path == "" })
}

func attachmentRank(a Attachment) int {
	switch {
	case a.Path == "":
		return 0
	case a.Thumbnail:
		return 1
	}
	return 2
}

// Merge adds to c what an earlier export saved and c lacks, so that a fetch
// that went worse than the last one never loses anything.
func (c *Conversation) Merge(old *Conversation) {
	for _, p := range old.Participants {
		if _, ok := c.Participant(p.ID); !ok {
			c.Participants = append(c.Participants, p)
		}
	}
	at := map[string]int{}
	for i, m := range c.Messages {
		at[m.ID] = i
	}
	overlap := false
	for _, o := range old.Messages {
		i, ok := at[o.ID]
		if !ok {
			c.Messages = append(c.Messages, o)
			continue
		}
		overlap = true
		m := &c.Messages[i]
		if m.Text == "" {
			m.Text = o.Text
		}
		for k, a := range o.Attachments {
			switch {
			case k >= len(m.Attachments):
				m.Attachments = append(m.Attachments, a)
			case attachmentRank(a) > attachmentRank(m.Attachments[k]):
				m.Attachments[k] = a
			}
		}
	}
	// A partial fetch is made whole by a complete earlier one it joins up with.
	c.Partial = c.Partial && (old.Partial || !overlap)
}

// ConversationFiles lists the saved conversations in name order. It does not
// use filepath.Glob, which misreads folder names containing "[".
func ConversationFiles(dir string) []string {
	entries, _ := os.ReadDir(filepath.Join(dir, "conversations"))
	var paths []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			paths = append(paths, filepath.Join(dir, "conversations", e.Name()))
		}
	}
	return paths
}

// Load reads every conversation in an archive directory.
func Load(dir string) ([]*Conversation, error) {
	paths := ConversationFiles(dir)
	if len(paths) == 0 {
		return nil, fmt.Errorf("no conversations found in %s", dir)
	}
	out := make([]*Conversation, 0, len(paths))
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var c Conversation
		if err := json.Unmarshal(data, &c); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		out = append(out, &c)
	}
	return out, nil
}
