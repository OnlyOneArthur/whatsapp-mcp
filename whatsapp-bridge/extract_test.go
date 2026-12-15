package main

import (
	"strings"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

const extractFixtureURL = "https://mmg.whatsapp.net/d/fixture"

func textMessage(text string) *waProto.Message {
	return &waProto.Message{Conversation: proto.String(text)}
}

func extendedTextMessage(text string) *waProto.Message {
	return &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{Text: proto.String(text)}}
}

func captionedImage(caption string) *waProto.Message {
	return &waProto.Message{ImageMessage: &waProto.ImageMessage{
		Caption: proto.String(caption), URL: proto.String(extractFixtureURL), DirectPath: proto.String("/d/fixture-image"),
		MediaKey: []byte("image-key"), FileSHA256: []byte("image-sha"), FileEncSHA256: []byte("image-enc-sha"),
		FileLength: proto.Uint64(11),
	}}
}

func captionedVideo(caption string) *waProto.Message {
	return &waProto.Message{VideoMessage: &waProto.VideoMessage{
		Caption: proto.String(caption), URL: proto.String(extractFixtureURL), DirectPath: proto.String("/d/fixture-video"),
		MediaKey: []byte("video-key"), FileSHA256: []byte("video-sha"), FileEncSHA256: []byte("video-enc-sha"),
		FileLength: proto.Uint64(22),
	}}
}

func stickerMessage() *waProto.Message {
	return &waProto.Message{StickerMessage: &waProto.StickerMessage{
		URL: proto.String(extractFixtureURL), DirectPath: proto.String("/d/fixture-sticker"),
		MediaKey: []byte("sticker-key"), FileSHA256: []byte("sticker-sha"), FileEncSHA256: []byte("sticker-enc-sha"),
		FileLength: proto.Uint64(44),
	}}
}

func captionedDocument(caption, filename string) *waProto.Message {
	return &waProto.Message{DocumentMessage: &waProto.DocumentMessage{
		Caption: proto.String(caption), FileName: proto.String(filename), URL: proto.String(extractFixtureURL), DirectPath: proto.String("/d/fixture-document"),
		MediaKey: []byte("document-key"), FileSHA256: []byte("document-sha"), FileEncSHA256: []byte("document-enc-sha"),
		FileLength: proto.Uint64(33),
	}}
}

func documentWithCaption(inner *waProto.Message) *waProto.Message {
	return &waProto.Message{DocumentWithCaptionMessage: &waProto.FutureProofMessage{Message: inner}}
}

// TestExtractTextContentKeepsPlainText pins the two shapes that already worked:
// plain conversation text and the extended text wrapper used for links/quotes.
func TestExtractTextContentKeepsPlainText(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  *waProto.Message
		want string
	}{
		{"conversation", textMessage("hello"), "hello"},
		{"extended text", extendedTextMessage("hello there"), "hello there"},
		{"image without caption", captionedImage(""), ""},
		{"video without caption", captionedVideo(""), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractTextContent(tc.msg); got != tc.want {
				t.Errorf("extractTextContent = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestExtractTextContentReadsCaptions covers the media caption fields that
// handleMessage and handleHistorySync previously dropped on the floor.
func TestExtractTextContentReadsCaptions(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  *waProto.Message
		want string
	}{
		{"image caption", captionedImage("image caption"), "image caption"},
		{"video caption", captionedVideo("video caption"), "video caption"},
		{"document caption", captionedDocument("document caption", "invoice.pdf"), "document caption"},
		{"document without caption", captionedDocument("", "invoice.pdf"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractTextContent(tc.msg); got != tc.want {
				t.Errorf("extractTextContent = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestExtractTextContentUnwrapsDocumentWithCaption covers the wrapper WhatsApp
// uses when a document carries a caption; without the unwrap the whole message
// is dropped because it has neither text nor media metadata.
func TestExtractTextContentUnwrapsDocumentWithCaption(t *testing.T) {
	msg := documentWithCaption(captionedDocument("wrapped caption", "invoice.pdf"))
	if got := extractTextContent(msg); got != "wrapped caption" {
		t.Errorf("extractTextContent = %q, want %q", got, "wrapped caption")
	}
	if got := extractTextContent(documentWithCaption(captionedDocument("", "invoice.pdf"))); got != "" {
		t.Errorf("captioned-less document text = %q, want empty", got)
	}
}

// TestExtractMediaInfoReportsMediaAndDocuments pins the metadata contract:
// media type, URL and key material survive for image, video and document.
func TestExtractMediaInfoReportsMediaAndDocuments(t *testing.T) {
	for _, tc := range []struct {
		name     string
		msg      *waProto.Message
		wantType string
		wantName string
	}{
		{"image", captionedImage("caption"), "image", ""},
		{"video", captionedVideo("caption"), "video", ""},
		{"document keeps filename", captionedDocument("caption", "invoice.pdf"), "document", "invoice.pdf"},
		{"document without filename", captionedDocument("caption", ""), "document", "document_"},
		{"sticker", stickerMessage(), "sticker", "sticker.webp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mediaType, filename, url, mediaKey, sha, encSHA, length, directPath := extractMediaInfo(tc.msg)
			if mediaType != tc.wantType {
				t.Fatalf("mediaType = %q, want %q", mediaType, tc.wantType)
			}
			if !strings.HasPrefix(filename, tc.wantName) {
				t.Errorf("filename = %q, want prefix %q", filename, tc.wantName)
			}
			if url != extractFixtureURL || directPath == "" || len(mediaKey) == 0 || len(sha) == 0 || len(encSHA) == 0 || length == 0 {
				t.Errorf("metadata incomplete: url=%q key=%d sha=%d encSHA=%d length=%d",
					url, len(mediaKey), len(sha), len(encSHA), length)
			}
		})
	}
}

func TestExtractMediaInfoReportsSticker(t *testing.T) {
	mediaType, filename, url, mediaKey, sha, encSHA, length, directPath := extractMediaInfo(stickerMessage())
	if mediaType != "sticker" || filename != "sticker.webp" || url != extractFixtureURL || directPath != "/d/fixture-sticker" {
		t.Fatalf("sticker = %q %q %q %q", mediaType, filename, url, directPath)
	}
	if len(mediaKey) == 0 || len(sha) == 0 || len(encSHA) == 0 || length != 44 {
		t.Fatalf("sticker metadata incomplete: key=%d sha=%d enc=%d length=%d", len(mediaKey), len(sha), len(encSHA), length)
	}
}

// TestExtractMediaInfoUnwrapsDocumentWithCaption covers the wrapped document
// metadata that was previously invisible to extractMediaInfo.
func TestExtractMediaInfoUnwrapsDocumentWithCaption(t *testing.T) {
	msg := documentWithCaption(captionedDocument("wrapped caption", "invoice.pdf"))
	mediaType, filename, url, mediaKey, sha, _, length, directPath := extractMediaInfo(msg)
	if mediaType != "document" || filename != "invoice.pdf" {
		t.Fatalf("wrapped document = %q %q, want document / invoice.pdf", mediaType, filename)
	}
	if url != extractFixtureURL || directPath != "/d/fixture-document" || len(mediaKey) == 0 || len(sha) == 0 || length != 33 {
		t.Errorf("wrapped document metadata incomplete: url=%q key=%d sha=%d length=%d", url, len(mediaKey), len(sha), length)
	}
}

// TestExtractLeavesPrivateWrappersOpaque pins the retention boundary: view-once
// and disappearing payloads are never unwrapped, so their text and media stay
// out of the store.
func TestExtractLeavesPrivateWrappersOpaque(t *testing.T) {
	inner := func() []struct {
		name string
		msg  *waProto.Message
	} {
		return []struct {
			name string
			msg  *waProto.Message
		}{
			{"text", textMessage("private text")},
			{"image with caption", captionedImage("private caption")},
			{"document with caption", documentWithCaption(captionedDocument("private document", "private.pdf"))},
		}
	}
	wrappers := []struct {
		name string
		wrap func(*waProto.Message) *waProto.Message
	}{
		{"view once", func(m *waProto.Message) *waProto.Message {
			return &waProto.Message{ViewOnceMessage: &waProto.FutureProofMessage{Message: m}}
		}},
		{"view once v2", func(m *waProto.Message) *waProto.Message {
			return &waProto.Message{ViewOnceMessageV2: &waProto.FutureProofMessage{Message: m}}
		}},
		{"view once v2 extension", func(m *waProto.Message) *waProto.Message {
			return &waProto.Message{ViewOnceMessageV2Extension: &waProto.FutureProofMessage{Message: m}}
		}},
		{"ephemeral", func(m *waProto.Message) *waProto.Message {
			return &waProto.Message{EphemeralMessage: &waProto.FutureProofMessage{Message: m}}
		}},
	}
	for _, wrapper := range wrappers {
		for _, payload := range inner() {
			t.Run(wrapper.name+"/"+payload.name, func(t *testing.T) {
				msg := wrapper.wrap(payload.msg)
				if got := extractTextContent(msg); got != "" {
					t.Errorf("text = %q, want empty for %s", got, wrapper.name)
				}
				if mediaType, filename, url, _, _, _, _, _ := extractMediaInfo(msg); mediaType != "" || filename != "" || url != "" {
					t.Errorf("media = %q/%q/%q, want empty for %s", mediaType, filename, url, wrapper.name)
				}
			})
		}
	}
}

// TestExtractDoesNotFollowNestedDocumentWithCaption pins the unwrap as a single
// level; WhatsApp does not nest this wrapper, and following it further would
// widen the surface the boundary tests protect.
func TestExtractDoesNotFollowNestedDocumentWithCaption(t *testing.T) {
	msg := documentWithCaption(documentWithCaption(captionedDocument("nested", "nested.pdf")))
	if got := extractTextContent(msg); got != "" {
		t.Errorf("text = %q, want empty for a doubly wrapped document", got)
	}
	if mediaType, _, _, _, _, _, _, _ := extractMediaInfo(msg); mediaType != "" {
		t.Errorf("mediaType = %q, want empty for a doubly wrapped document", mediaType)
	}
}

// TestExtractHandlesNilMessages pins panic safety for nil messages and for
// wrappers whose inner message is missing.
func TestExtractHandlesNilMessages(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  *waProto.Message
	}{
		{"nil message", nil},
		{"empty document with caption", &waProto.Message{DocumentWithCaptionMessage: &waProto.FutureProofMessage{}}},
		{"empty view once", &waProto.Message{ViewOnceMessage: &waProto.FutureProofMessage{}}},
		{"empty ephemeral", &waProto.Message{EphemeralMessage: &waProto.FutureProofMessage{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractTextContent(tc.msg); got != "" {
				t.Errorf("text = %q, want empty", got)
			}
			if mediaType, filename, url, key, sha, enc, length, directPath := extractMediaInfo(tc.msg); mediaType != "" || filename != "" || url != "" ||
				directPath != "" || key != nil || sha != nil || enc != nil || length != 0 {
				t.Errorf("media = %q/%q/%q/%v/%v/%v/%d, want zero values", mediaType, filename, url, key, sha, enc, length)
			}
		})
	}
}

// TestHistorySyncStoresCaptionedDocumentAndSkipsPrivate is the end-to-end
// guard: history ingestion must persist the wrapped document (caption plus
// document metadata) and must keep skipping view-once and ephemeral payloads.
func TestHistorySyncStoresCaptionedDocumentAndSkipsPrivate(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	jid := types.NewJID("100", types.DefaultUserServer)
	if _, err := store.db.Exec("INSERT INTO chats VALUES (?, ?, ?)", jid.String(), "fixture", time.Unix(10, 0)); err != nil {
		t.Fatal(err)
	}
	entry := func(id string, seconds uint64, msg *waProto.Message) *waProto.HistorySyncMsg {
		return &waProto.HistorySyncMsg{Message: &waProto.WebMessageInfo{
			Key: &waProto.MessageKey{ID: proto.String(id)}, MessageTimestamp: proto.Uint64(seconds), Message: msg,
		}}
	}
	handleHistorySync(t.Context(), nil, store, ownAccount(types.JID{}), &events.HistorySync{Data: &waProto.HistorySync{
		Conversations: []*waProto.Conversation{{
			ID: proto.String(jid.String()),
			Messages: []*waProto.HistorySyncMsg{
				entry("doc", 100, documentWithCaption(captionedDocument("monthly invoice", "invoice.pdf"))),
				entry("view-once", 101, &waProto.Message{ViewOnceMessageV2: &waProto.FutureProofMessage{
					Message: captionedImage("private caption"),
				}}),
				entry("ephemeral", 102, &waProto.Message{EphemeralMessage: &waProto.FutureProofMessage{
					Message: textMessage("disappearing text"),
				}}),
			},
		}},
	}}, waLog.Stdout("test", "INFO", false))

	var count int
	if err := store.db.QueryRow("SELECT count(*) FROM messages").Scan(&count); err != nil || count != 1 {
		t.Fatalf("message count = %d, want 1; err = %v", count, err)
	}
	var content, mediaType, filename string
	if err := store.db.QueryRow(`SELECT content, media_type, filename FROM messages WHERE id='doc'`).
		Scan(&content, &mediaType, &filename); err != nil {
		t.Fatalf("stored document row: %v", err)
	}
	if content != "monthly invoice" || mediaType != "document" || filename != "invoice.pdf" {
		t.Errorf("stored document = %q/%q/%q, want caption/document/invoice.pdf", content, mediaType, filename)
	}
	var skipped int
	if err := store.db.QueryRow(`SELECT count(*) FROM messages WHERE id IN ('view-once','ephemeral')`).Scan(&skipped); err != nil || skipped != 0 {
		t.Errorf("private messages stored = %d, want 0; err = %v", skipped, err)
	}
}
