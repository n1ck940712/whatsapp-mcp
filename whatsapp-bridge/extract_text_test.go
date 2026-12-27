package main

import (
	"context"
	"testing"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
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

func TestOwnNumberCommandsAreWebhooked(t *testing.T) {
	if !shouldNotifyInbound(true, "\\merge\nMEGA VELOCITY MOTORSPORT SDN BHD\n") {
		t.Fatal("merge reply")
	}
	if !shouldNotifyInbound(true, "\\forcesign") {
		t.Fatal("forcesign")
	}
	if !shouldNotifyInbound(true, "/force-sign") {
		t.Fatal("force-sign")
	}
	if shouldNotifyInbound(true, "I’m ready — what do you need?") {
		t.Fatal("own chatter")
	}
	if !shouldNotifyInbound(false, "hello") {
		t.Fatal("someone else")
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

type knownNumbers struct {
	store.NoopStore
	numbers map[types.JID]types.JID
}

func (k *knownNumbers) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	return k.numbers[lid], nil
}

func TestSenderPhoneIsTheNumberNotTheLID(t *testing.T) {
	number := types.NewJID("60123456789", types.DefaultUserServer)
	lid := types.NewJID("123456789012345", types.HiddenUserServer)
	linkedDevice := types.JID{User: lid.User, Server: lid.Server, Device: 3}
	known := &knownNumbers{numbers: map[types.JID]types.JID{lid: number}}
	unknown := &knownNumbers{}
	cases := []struct {
		name   string
		lids   store.LIDStore
		source types.MessageSource
		want   string
	}{
		{"sent by number", unknown, types.MessageSource{Sender: number}, "60123456789"},
		{"sent by LID with the number beside it", unknown, types.MessageSource{Sender: lid, SenderAlt: number}, "60123456789"},
		{"sent by LID seen before", known, types.MessageSource{Sender: lid}, "60123456789"},
		{"sent from a linked device", known, types.MessageSource{Sender: linkedDevice}, "60123456789"},
		{"number not known", unknown, types.MessageSource{Sender: lid}, "123456789012345"},
	}
	for _, c := range cases {
		if got := senderPhone(c.lids, c.source); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
