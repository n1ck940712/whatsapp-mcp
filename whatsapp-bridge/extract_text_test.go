package main

import (
	"testing"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"google.golang.org/protobuf/proto"
)

func TestExtractTextContentReadsImageCaption(t *testing.T) {
	msg := &waProto.Message{
		ImageMessage: &waProto.ImageMessage{
			Caption: proto.String(`\create-qr`),
		},
	}
	if got := extractTextContent(msg); got != `\create-qr` {
		t.Fatalf("image caption: got %q", got)
	}
}

func TestExtractTextContentReadsWrappedDocumentCaption(t *testing.T) {
	msg := &waProto.Message{
		DocumentWithCaptionMessage: &waProto.FutureProofMessage{
			Message: &waProto.Message{
				DocumentMessage: &waProto.DocumentMessage{
					Caption: proto.String("/create-qr"),
				},
			},
		},
	}
	if got := extractTextContent(msg); got != "/create-qr" {
		t.Fatalf("document caption: got %q", got)
	}
}

func TestQuotedMessageIDReadsReplyTarget(t *testing.T) {
	msg := &waProto.Message{
		ExtendedTextMessage: &waProto.ExtendedTextMessage{
			Text: proto.String(`\createqr`),
			ContextInfo: &waProto.ContextInfo{
				StanzaID: proto.String("QUOTED123"),
			},
		},
	}
	if got := quotedMessageID(msg); got != "QUOTED123" {
		t.Fatalf("quoted id: got %q", got)
	}
	if got := extractTextContent(msg); got != `\createqr` {
		t.Fatalf("reply text: got %q", got)
	}
}

func TestExtractTextContentPrefersConversationText(t *testing.T) {
	msg := &waProto.Message{
		Conversation: proto.String("hello"),
	}
	if got := extractTextContent(msg); got != "hello" {
		t.Fatalf("conversation: got %q", got)
	}
}
