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

func TestExtractTextContentPrefersConversationText(t *testing.T) {
	msg := &waProto.Message{
		Conversation: proto.String("hello"),
	}
	if got := extractTextContent(msg); got != "hello" {
		t.Fatalf("conversation: got %q", got)
	}
}
