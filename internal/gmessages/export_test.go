package gmessages

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/preswifi/mv2ios/internal/archive"
)

// fakePhone answers an export with two conversations.
type fakePhone struct {
	fail    string // conversation whose messages cannot be fetched
	fetched []string
}

func (f *fakePhone) ListConversations(_ context.Context, req *gmproto.ListConversationsRequest) (*gmproto.ListConversationsResponse, error) {
	if req.Folder != gmproto.ListConversationsRequest_INBOX || req.Cursor != nil {
		return &gmproto.ListConversationsResponse{}, nil
	}
	people := []*gmproto.Participant{
		{ID: &gmproto.SmallInfo{ParticipantID: "me", Number: "+15559990000"}, IsMe: true},
		{ID: &gmproto.SmallInfo{ParticipantID: "a", Number: "+15550001111"}, FullName: "Alice"},
	}
	return &gmproto.ListConversationsResponse{Conversations: []*gmproto.Conversation{
		{ConversationID: "1", Name: "Alice", Participants: people},
		{ConversationID: "2", Name: "Zoë 🎈", Participants: people},
	}}, nil
}

func (f *fakePhone) GetConversation(context.Context, string) (*gmproto.Conversation, error) {
	return nil, nil
}

func (f *fakePhone) FetchMessages(_ context.Context, id string, _ int64, _ *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
	if id == f.fail {
		return nil, fmt.Errorf("HTTP 401")
	}
	f.fetched = append(f.fetched, id)
	text := &gmproto.MessageInfo{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "hi 👋"}}}
	photo := &gmproto.MessageInfo{Data: &gmproto.MessageInfo_MediaContent{MediaContent: &gmproto.MediaContent{
		MediaID: "m", MediaName: "a.png", MimeType: "image/png"}}}
	return &gmproto.ListMessagesResponse{Messages: []*gmproto.Message{
		{MessageID: id + "-1", ParticipantID: "a", Timestamp: 1700000000000000, Type: 4, MessageInfo: []*gmproto.MessageInfo{text, photo}},
	}}, nil
}

func (f *fakePhone) GetFullSizeImage(context.Context, string, string) (*gmproto.GetFullSizeImageResponse, error) {
	return nil, nil
}

func (f *fakePhone) DownloadMedia(string, []byte) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("png")), nil
}

func TestExportAndResume(t *testing.T) {
	dir := t.TempDir()
	logf := func(string, ...any) {}

	// The sign-in stops working at the second conversation.
	first := &fakePhone{fail: "2"}
	_, err := (&Client{api: first}).Export(context.Background(), dir, ExportOptions{}, logf)
	if err == nil || !isSignedOut(err) {
		t.Fatalf("err = %v, want signed out", err)
	}

	second := &fakePhone{}
	stats, err := (&Client{api: second}).Export(context.Background(), dir, ExportOptions{Parallel: 3}, logf)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Skipped != 1 || stats.Conversations != 1 || stats.Media != 1 || len(second.fetched) != 1 || second.fetched[0] != "2" {
		t.Fatalf("resume: %+v, fetched %q", stats, second.fetched)
	}
	convs, err := archive.Load(dir)
	if err != nil || len(convs) != 2 {
		t.Fatalf("%d conversations, %v", len(convs), err)
	}
	m := convs[1].Messages[0]
	if m.Text != "hi 👋" || m.FromMe || m.Protocol != archive.ProtocolRCS || len(m.Attachments) != 1 {
		t.Fatalf("message = %+v", m)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, filepath.FromSlash(m.Attachments[0].Path))); string(data) != "png" {
		t.Fatalf("attachment = %q", data)
	}
}

func TestOpenWithoutSignIn(t *testing.T) {
	session := filepath.Join(t.TempDir(), "session.json")
	if _, err := Open(context.Background(), session); err == nil || !strings.Contains(err.Error(), "not paired") {
		t.Errorf("err = %v", err)
	}
	if err := Unpair(context.Background(), session, t.Logf); err == nil {
		t.Error("unpair without a sign-in succeeded")
	}
}
