package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal"
	"github.com/rs/zerolog"

	"bytes"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

// Database handler for storing message history
type MessageStore struct {
	db *sql.DB
}

var (
	storeBasePath string
)

type leveledLogger interface {
	Errorf(msg string, args ...interface{})
	Warnf(msg string, args ...interface{})
	Infof(msg string, args ...interface{})
	Debugf(msg string, args ...interface{})
}

type zerologAdapter struct {
	base   *zerolog.Logger
	module string
}

var _ waLog.Logger = (*zerologAdapter)(nil)
var _ leveledLogger = (*zerologAdapter)(nil)

func newZerologAdapter(base *zerolog.Logger, module string) *zerologAdapter {
	return &zerologAdapter{
		base:   base,
		module: module,
	}
}

func (l *zerologAdapter) scoped() *zerolog.Logger {
	if l.base == nil {
		logger := zerolog.New(io.Discard)
		return &logger
	}
	if l.module == "" {
		return l.base
	}
	scoped := l.base.With().Str("module", l.module).Logger()
	return &scoped
}

func (l *zerologAdapter) Errorf(msg string, args ...interface{}) {
	l.scoped().Error().Msgf(msg, args...)
}

func (l *zerologAdapter) Warnf(msg string, args ...interface{}) {
	l.scoped().Warn().Msgf(msg, args...)
}

func (l *zerologAdapter) Infof(msg string, args ...interface{}) {
	l.scoped().Info().Msgf(msg, args...)
}

func (l *zerologAdapter) Debugf(msg string, args ...interface{}) {
	l.scoped().Debug().Msgf(msg, args...)
}

func (l *zerologAdapter) Sub(module string) waLog.Logger {
	var combined string
	if l.module == "" {
		combined = module
	} else {
		combined = l.module + "/" + module
	}
	return &zerologAdapter{
		base:   l.base,
		module: combined,
	}
}

func init() {
	storeBasePath = strings.TrimSpace(os.Getenv("WA_DB_PATH"))
}

func proxyAwareHTTPClient() *http.Client {
	px := strings.TrimSpace(os.Getenv("WA_PROXY"))
	if px == "" {
		return http.DefaultClient
	}
	u, err := url.Parse(px)
	if err != nil {
		return http.DefaultClient
	}
	return &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyURL(u)},
	}
}

func resolveStoreBasePath(base string) (string, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		return "", fmt.Errorf("WA_DB_PATH not set")
	}
	if !filepath.IsAbs(base) {
		base = filepath.Join("/app/whatsapp-bridge", base)
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", fmt.Errorf("mkdir %s: %w", base, err)
	}
	return base, nil
}

func sqliteDSN(path string) string {
	return fmt.Sprintf(
		"file:%s?mode=rwc&_foreign_keys=on&_busy_timeout=30000",
		filepath.ToSlash(path),
	)
}

// Initialize message store
func NewMessageStore(logger leveledLogger) (*MessageStore, error) {
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(storeBasePath, 0755); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages
	absBase, err := resolveStoreBasePath(storeBasePath)
	if err != nil {
		return nil, err
	}
	messagesDBPath := filepath.Join(absBase, "messages.db")
	logger.Infof("Opening message SQLite database at %s", messagesDBPath)
	db, err := sql.Open("sqlite3", sqliteDSN(messagesDBPath))
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	// Create tables if they don't exist
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	return &MessageStore{db: db}, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// Store a chat in the database
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	_, err := store.db.Exec(
		"INSERT OR REPLACE INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
		jid, name, lastMessageTime,
	)
	return err
}

// Store a message in the database
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	_, err := store.db.Exec(
		`INSERT OR REPLACE INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength,
	)
	return err
}

// Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	rows, err := store.db.Query(
		"SELECT sender, content, timestamp, is_from_me, media_type, filename FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
		chatJID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp
		messages = append(messages, msg)
	}

	return messages, nil
}

// Get all chats
func (store *MessageStore) GetChats() (map[string]time.Time, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]time.Time)
	for rows.Next() {
		var jid string
		var lastMessageTime time.Time
		err := rows.Scan(&jid, &lastMessageTime)
		if err != nil {
			return nil, err
		}
		chats[jid] = lastMessageTime
	}

	return chats, nil
}

// Extract text content from a message, including a media caption.
func extractTextContent(msg *waProto.Message) string {
	return extractTextContentDepth(msg, 0)
}

func extractTextContentDepth(msg *waProto.Message, depth int) string {
	if msg == nil || depth > 4 {
		return ""
	}

	if text := msg.GetConversation(); text != "" {
		return text
	}
	if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		if text := extendedText.GetText(); text != "" {
			return text
		}
	}
	if image := msg.GetImageMessage(); image != nil {
		if caption := image.GetCaption(); caption != "" {
			return caption
		}
	}
	if video := msg.GetVideoMessage(); video != nil {
		if caption := video.GetCaption(); caption != "" {
			return caption
		}
	}
	if document := msg.GetDocumentMessage(); document != nil {
		if caption := document.GetCaption(); caption != "" {
			return caption
		}
	}

	for _, inner := range []*waProto.Message{
		futureProofMessage(msg.GetDocumentWithCaptionMessage()),
		futureProofMessage(msg.GetEphemeralMessage()),
		futureProofMessage(msg.GetViewOnceMessage()),
		futureProofMessage(msg.GetViewOnceMessageV2()),
		futureProofMessage(msg.GetViewOnceMessageV2Extension()),
	} {
		if text := extractTextContentDepth(inner, depth+1); text != "" {
			return text
		}
	}
	return ""
}

// quotedMessageID is the id of the message this one replies to.
func quotedMessageID(msg *waProto.Message) string {
	return quotedMessageIDDepth(msg, 0)
}

func quotedMessageIDDepth(msg *waProto.Message, depth int) string {
	if msg == nil || depth > 4 {
		return ""
	}
	if id := stanzaID(contextInfos(msg)...); id != "" {
		return id
	}
	for _, inner := range []*waProto.Message{
		futureProofMessage(msg.GetDocumentWithCaptionMessage()),
		futureProofMessage(msg.GetEphemeralMessage()),
		futureProofMessage(msg.GetViewOnceMessage()),
		futureProofMessage(msg.GetViewOnceMessageV2()),
		futureProofMessage(msg.GetViewOnceMessageV2Extension()),
	} {
		if id := quotedMessageIDDepth(inner, depth+1); id != "" {
			return id
		}
	}
	return ""
}

func contextInfos(msg *waProto.Message) []*waProto.ContextInfo {
	infos := make([]*waProto.ContextInfo, 0, 4)
	if extended := msg.GetExtendedTextMessage(); extended != nil {
		infos = append(infos, extended.GetContextInfo())
	}
	if image := msg.GetImageMessage(); image != nil {
		infos = append(infos, image.GetContextInfo())
	}
	if document := msg.GetDocumentMessage(); document != nil {
		infos = append(infos, document.GetContextInfo())
	}
	if video := msg.GetVideoMessage(); video != nil {
		infos = append(infos, video.GetContextInfo())
	}
	return infos
}

func stanzaID(infos ...*waProto.ContextInfo) string {
	for _, info := range infos {
		if info == nil {
			continue
		}
		if id := strings.TrimSpace(info.GetStanzaID()); id != "" {
			return id
		}
	}
	return ""
}

func futureProofMessage(wrapper *waProto.FutureProofMessage) *waProto.Message {
	if wrapper == nil {
		return nil
	}
	return wrapper.GetMessage()
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	MediaPath string `json:"media_path,omitempty"`
}

type SendContactRequest struct {
	Recipient string `json:"recipient"` // "60123456789" or "60123456789@s.whatsapp.net"
	FullName  string `json:"full_name"`
	Phone     string `json:"phone"` // E.164, e.g. "+60123456789"
	Org       string `json:"org,omitempty"`
	Title     string `json:"title,omitempty"`
	Email     string `json:"email,omitempty"`
}

type SendDocumentRequest struct {
	Recipient string `json:"recipient"`
	Filename  string `json:"filename"`
	Caption   string `json:"caption,omitempty"`
	Data      string `json:"data"`
	DataB64   string `json:"data_base64"`
}

type ReactRequest struct {
	ChatJID   string `json:"chat_jid"`
	SenderJID string `json:"sender_jid"`
	MessageID string `json:"message_id"`
	Emoji     string `json:"emoji"`
}

func parseRecipientJID(recipient string) (types.JID, error) {
	recipient = strings.TrimSpace(recipient)
	if strings.Contains(recipient, "@") {
		return types.ParseJID(recipient)
	}
	if strings.HasPrefix(recipient, "120363") {
		return types.JID{User: recipient, Server: "g.us"}, nil
	}
	if len(recipient) >= 14 && !strings.HasPrefix(recipient, "60") {
		return types.JID{User: recipient, Server: "lid"}, nil
	}
	return types.JID{User: recipient, Server: "s.whatsapp.net"}, nil
}

func sendWhatsAppReaction(client *whatsmeow.Client, chatJID, senderJID, messageID, emoji string, logger leveledLogger) (bool, string) {
	if !client.IsConnected() {
		logger.Warnf("Cannot react in %s: client not connected", chatJID)
		return false, "Not connected to WhatsApp"
	}

	chat, err := types.ParseJID(strings.TrimSpace(chatJID))
	if err != nil {
		return false, fmt.Sprintf("Error parsing chat JID: %v", err)
	}
	sender, err := types.ParseJID(strings.TrimSpace(senderJID))
	if err != nil {
		return false, fmt.Sprintf("Error parsing sender JID: %v", err)
	}

	_, err = client.SendMessage(
		context.Background(),
		chat,
		client.BuildReaction(chat, sender, messageID, emoji),
	)
	if err != nil {
		return false, fmt.Sprintf("Error sending reaction: %v", err)
	}
	return true, "reacted"
}

// Function to send a WhatsApp message
func sendWhatsAppMessage(client *whatsmeow.Client, recipient string, message string, mediaPath string, datastore *MessageStore, logger leveledLogger) (bool, string) {
	if !client.IsConnected() {
		logger.Warnf("Cannot send message to %s: client not connected", recipient)
		return false, "Not connected to WhatsApp"
	}

	recipientJID, err := parseRecipientJID(recipient)
	if err != nil {
		return false, fmt.Sprintf("Error parsing JID: %v", err)
	}

	msg := &waProto.Message{}

	// Check if we have media to send
	if mediaPath != "" {
		// Read media file
		mediaData, err := os.ReadFile(mediaPath)
		if err != nil {
			return false, fmt.Sprintf("Error reading media file: %v", err)
		}

		// Determine media type and mime type based on file extension
		fileExt := strings.ToLower(mediaPath[strings.LastIndex(mediaPath, ".")+1:])
		var mediaType whatsmeow.MediaType
		var mimeType string

		// Handle different media types
		switch fileExt {
		// Image types
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		// Audio types
		case "ogg":
			mediaType = whatsmeow.MediaAudio
			mimeType = "audio/ogg; codecs=opus"

		// Video types
		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		case "pdf":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/pdf"

		// Document types (for any other file type)
		default:
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/octet-stream"
		}

		// Upload media to WhatsApp servers
		resp, err := client.Upload(context.Background(), mediaData, mediaType)
		if err != nil {
			logger.Errorf("Failed to upload media %s: %v", mediaPath, err)
			return false, fmt.Sprintf("Error uploading media: %v", err)
		}

		logger.Infof("Media uploaded for %s: %+v", recipient, resp)

		// Create the appropriate message type based on media type
		switch mediaType {
		case whatsmeow.MediaImage:
			msg.ImageMessage = &waProto.ImageMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaAudio:
			// Handle ogg audio files
			var seconds uint32 = 30 // Default fallback
			var waveform []byte = nil

			// Try to analyze the ogg file
			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(mediaData, logger)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					logger.Errorf("Failed to analyze Ogg Opus file %s: %v", mediaPath, err)
					return false, fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err)
				}
			} else {
				logger.Warnf("Media %s is not an Ogg Opus file (mime=%s)", mediaPath, mimeType)
			}

			msg.AudioMessage = &waProto.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
			}
		case whatsmeow.MediaVideo:
			msg.VideoMessage = &waProto.VideoMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaDocument:
			fileName := filepath.Base(mediaPath)
			document := &waProto.DocumentMessage{
				Title:         proto.String(fileName),
				FileName:      proto.String(fileName),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
			if strings.TrimSpace(message) != "" {
				document.Caption = proto.String(message)
			}
			msg.DocumentMessage = document
		}
	} else {
		msg.Conversation = proto.String(message)
	}

	// Send message
	SendMessageResponse, err := client.SendMessage(context.Background(), recipientJID, msg)
	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err)
	}

	logger.Infof("SendMessageResponse: %+v", SendMessageResponse)

	err = datastore.StoreChat(recipientJID.String(), recipient, SendMessageResponse.Timestamp)
	if err != nil {
		logger.Errorf("Failed to store chat for %s: %v", recipientJID.String(), err)
		return false, fmt.Sprintf("Failed to store chat: %v", err)
	}

	err = datastore.StoreMessage(
		SendMessageResponse.ID,
		recipientJID.String(),
		client.Store.ID.User,
		message,
		SendMessageResponse.Timestamp,
		true,
		"",
		"",
		"",
		nil,
		nil,
		nil,
		0,
	)

	if err != nil {
		logger.Errorf("Failed to store outgoing message record for %s: %v", recipientJID.String(), err)
		return false, fmt.Sprintf("Failed to store message: %v", err)
	}

	// Log message reception
	timestamp := SendMessageResponse.Timestamp
	direction := "→"

	// Log based on message type
	if message != "" {
		logger.Infof("[%s] %s %s: %s", timestamp, direction, recipientJID.String(), message)
	}

	return true, fmt.Sprintf("Message sent to %s", recipient)
}

func mediaLocation(directPath, mediaURL string) string {
	if path := strings.TrimSpace(directPath); path != "" {
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		return path
	}
	return deriveDirectPath(mediaURL)
}

func deriveDirectPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "/") {
		return raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.EscapedPath() == "" {
		return ""
	}
	return parsed.RequestURI()
}

// Extract media info from a message
func extractMediaInfo(msg *waProto.Message) (mediaType string, filename string, mediaURL string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", nil, nil, nil, 0
	}

	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + time.Now().Format("20060102_150405") + ".jpg",
			mediaLocation(img.GetDirectPath(), img.GetURL()), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + time.Now().Format("20060102_150405") + ".mp4",
			mediaLocation(vid.GetDirectPath(), vid.GetURL()), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + time.Now().Format("20060102_150405") + ".ogg",
			mediaLocation(aud.GetDirectPath(), aud.GetURL()), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := doc.GetFileName()
		if filename == "" {
			filename = "document_" + time.Now().Format("20060102_150405")
		}
		return "document", filename,
			mediaLocation(doc.GetDirectPath(), doc.GetURL()), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	return "", "", "", nil, nil, nil, 0
}

// Handle regular incoming messages with media support
func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger leveledLogger) {
	// Save message to database
	chatJID := msg.Info.Chat.String()
	sender := msg.Info.Sender.User

	// Get appropriate chat name (pass nil for conversation since we don't have one for regular messages)
	name := GetChatName(client, messageStore, msg.Info.Chat, chatJID, nil, sender, logger)

	// Update chat in database with the message timestamp (keeps last message time updated)
	err := messageStore.StoreChat(chatJID, name, msg.Info.Timestamp)
	if err != nil {
		logger.Warnf("Failed to store chat: %v", err)
	}

	// Extract text content
	content := extractTextContent(msg.Message)

	// Extract media info
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message)

	// Skip if there's no content and no media
	if content == "" && mediaType == "" {
		return
	}

	// Store message in database
	err = messageStore.StoreMessage(
		msg.Info.ID,
		chatJID,
		sender,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
	)

	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
	} else {
		// Log message reception
		timestamp := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
		direction := "←"
		if msg.Info.IsFromMe {
			direction = "→"
		}

		// Log based on message type
		if mediaType != "" {
			logger.Infof("[%s] %s %s: [%s: %s] %s", timestamp, direction, sender, mediaType, filename, content)
		} else if content != "" {
			logger.Infof("[%s] %s %s: %s", timestamp, direction, sender, content)
		}
	}

	notifyInboundWebhook(client.Store.LIDs, msg, content, mediaType, filename, chatJID, sender, logger)
}

// senderPhone is the sender's WhatsApp number, digits only. WhatsApp often
// names people by a LID, an ID that says nothing about their number. The LID
// is returned when the number is not known.
func senderPhone(lids store.LIDStore, source types.MessageSource) string {
	for _, jid := range []types.JID{source.Sender, source.SenderAlt} {
		if jid.Server == types.DefaultUserServer {
			return jid.User
		}
	}
	if number, err := lids.GetPNForLID(context.Background(), source.Sender.ToNonAD()); err == nil && number.User != "" {
		return number.User
	}
	return source.Sender.User
}

// ownAccountCommand is a reply or caption the operator sends from the linked
// WhatsApp number. Other messages from that number, including this bridge's
// own replies, are not posted back to Leadgen.
var ownAccountCommand = regexp.MustCompile(`(?i)^[\\/](?:merge(?:-contract)?|force-?sign)\b`)

func shouldNotifyInbound(isFromMe bool, content string) bool {
	if !isFromMe {
		return true
	}
	return ownAccountCommand.MatchString(strings.TrimSpace(content))
}

func notifyInboundWebhook(lids store.LIDStore, msg *events.Message, content, mediaType, filename, chatJID, sender string, logger leveledLogger) {
	if !shouldNotifyInbound(msg.Info.IsFromMe, content) {
		return
	}

	path := strings.TrimSpace(os.Getenv("APP_WEBHOOK_PATH"))
	if path == "" {
		path = "/api/v1/webhooks/whatsapp"
	}

	payload := map[string]any{
		"type":       "message_in",
		"phone":      senderPhone(lids, msg.Info.MessageSource),
		"sender":     sender,
		"sender_jid": msg.Info.Sender.ToNonAD().String(),
		"chat_jid":   chatJID,
		"message_id": msg.Info.ID,
		"content":    content,
		"media_type": mediaType,
		"filename":   filename,
		"is_from_me": msg.Info.IsFromMe,
		"is_group":   msg.Info.Chat.Server == types.GroupServer,
	}
	quoted := quotedMessageID(msg.Message)
	if quoted != "" {
		payload["quoted_message_id"] = quoted
	}

	logger.Infof(
		"Triggering webhook for chat %s (sender %s media=%s quoted=%s)",
		chatJID,
		sender,
		mediaType,
		quoted,
	)
	giveUp := time.Now().Add(webhookGiveUp)
	webhookQueue <- func() {
		if err := postJSON(path, payload, giveUp); err != nil {
			logger.Errorf("Webhook POST failed: %v", err)
			return
		}
		logger.Infof("Webhook POST succeeded")
	}
}

// How long a message waits for Leadgen's API, which is gone for some seconds in every deploy.
const webhookGiveUp = 2 * time.Minute

var webhookRetryEvery = time.Second

// webhookQueue posts one message at a time, so the ones that waited still arrive in the order they were sent.
var webhookQueue = make(chan func(), 1000)

func init() {
	go func() {
		for post := range webhookQueue {
			post()
		}
	}()
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success    bool   `json:"success"`
	Message    string `json:"message"`
	Filename   string `json:"filename,omitempty"`
	Path       string `json:"path,omitempty"`
	MediaType  string `json:"media_type,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
}

// Store additional media info in the database
func (store *MessageStore) StoreMediaInfo(id, chatJID, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	_, err := store.db.Exec(
		"UPDATE messages SET url = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	err := store.db.QueryRow(
		"SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

func mediaCachePath(chatJID, messageID, filename string) (string, error) {
	chatDir := filepath.Join(storeBasePath, strings.ReplaceAll(chatJID, ":", "_"))
	safeID := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(strings.TrimSpace(messageID))
	if safeID == "" || safeID == "." || safeID == ".." {
		safeID = "message"
	}
	safeName := filepath.Base(strings.TrimSpace(filename))
	if safeName == "" || safeName == "." || safeName == ".." {
		safeName = "media"
	}
	dir := filepath.Join(chatDir, safeID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	return filepath.Join(dir, safeName), nil
}

func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string, logger leveledLogger) (bool, string, string, string, []byte, error) {
	mediaType, filename, storedLocation, mediaKey, fileSHA256, fileEncSHA256, _, err := messageStore.GetMediaInfo(messageID, chatJID)
	if err != nil {
		err = messageStore.db.QueryRow(
			"SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
			messageID, chatJID,
		).Scan(&mediaType, &filename)
		if err != nil {
			return false, "", "", "", nil, fmt.Errorf("failed to find message: %v", err)
		}
	}

	if mediaType == "" {
		return false, "", "", "", nil, fmt.Errorf("not a media message")
	}

	localPath, err := mediaCachePath(chatJID, messageID, filename)
	if err != nil {
		return false, "", "", "", nil, fmt.Errorf("failed to create media directory: %v", err)
	}
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return false, "", "", "", nil, fmt.Errorf("failed to get absolute path: %v", err)
	}

	if _, err := os.Stat(localPath); err == nil {
		data, readErr := os.ReadFile(localPath)
		if readErr != nil {
			return false, "", "", "", nil, fmt.Errorf("failed to read existing media: %v", readErr)
		}
		logger.Infof("Reusing cached media for messageID=%s path=%s", messageID, absPath)
		return true, mediaType, filename, absPath, data, nil
	}

	directPath := deriveDirectPath(storedLocation)
	if directPath == "" || len(mediaKey) == 0 || len(fileEncSHA256) == 0 {
		return false, "", "", "", nil, fmt.Errorf("incomplete media information for download")
	}

	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	default:
		return false, "", "", "", nil, fmt.Errorf("unsupported media type: %s", mediaType)
	}

	logger.Infof("Attempting to download media; messageID=%s chatJID=%s directPath=%s", messageID, chatJID, directPath)

	mediaData, err := client.DownloadMediaWithPath(
		context.Background(),
		directPath,
		fileEncSHA256,
		fileSHA256,
		mediaKey,
		waMediaType,
		"",
		false,
	)
	if err != nil {
		return false, "", "", "", nil, fmt.Errorf("failed to download media: %v", err)
	}

	if err := os.WriteFile(localPath, mediaData, 0644); err != nil {
		return false, "", "", "", nil, fmt.Errorf("failed to save media file: %v", err)
	}

	logger.Infof("Successfully downloaded %s media to %s (%d bytes)", mediaType, absPath, len(mediaData))
	return true, mediaType, filename, absPath, mediaData, nil
}

// Start a REST API server to expose the WhatsApp client functionality
// Note: Only WhatsApp traffic uses WA_PROXY (if set). App webhooks use direct connections.
func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, port int, logger leveledLogger) {
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		connected := client.IsConnected()
		loggedIn := client.IsLoggedIn()
		ready := connected && loggedIn
		w.Header().Set("Content-Type", "application/json")
		if !ready {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		if r.Method == http.MethodHead {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ready":     ready,
			"connected": connected,
			"logged_in": loggedIn,
		})
	})

	// Handler for sending messages
	http.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			logger.Warnf("Invalid send request payload: %v", err)
			return
		}

		// Validate request
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" {
			http.Error(w, "Message or media path is required", http.StatusBadRequest)
			return
		}

		logger.Infof("Received request to send message; recipient=%s message=%q media=%s", req.Recipient, req.Message, req.MediaPath)

		// Send the message
		success, message := sendWhatsAppMessage(client, req.Recipient, req.Message, req.MediaPath, messageStore, logger)
		logger.Infof("Send result for %s: success=%t detail=%s", req.Recipient, success, message)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Set appropriate status code
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}

		// Send response
		_ = json.NewEncoder(w).Encode(SendMessageResponse{
			Success: success,
			Message: message,
		})
	})

	http.HandleFunc("/api/send-document", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req SendDocumentRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			logger.Warnf("Invalid send-document request payload: %v", err)
			return
		}
		encoded := strings.TrimSpace(req.DataB64)
		if encoded == "" {
			encoded = strings.TrimSpace(req.Data)
		}
		if req.Recipient == "" || encoded == "" {
			http.Error(w, "Recipient and data are required", http.StatusBadRequest)
			return
		}

		payload, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			http.Error(w, "Invalid base64 data", http.StatusBadRequest)
			return
		}

		filename := strings.TrimSpace(req.Filename)
		if filename == "" {
			filename = "document.pdf"
		}
		filename = filepath.Base(filename)

		tmpDir, err := os.MkdirTemp("", "wa-doc-*")
		if err != nil {
			http.Error(w, "Failed to create temp dir", http.StatusInternalServerError)
			return
		}
		defer os.RemoveAll(tmpDir)
		tmpPath := filepath.Join(tmpDir, filename)
		if err := os.WriteFile(tmpPath, payload, 0o600); err != nil {
			http.Error(w, "Failed to write temp file", http.StatusInternalServerError)
			return
		}

		logger.Infof("Received request to send document; recipient=%s filename=%s bytes=%d", req.Recipient, filename, len(payload))
		success, message := sendWhatsAppMessage(client, req.Recipient, req.Caption, tmpPath, messageStore, logger)
		logger.Infof("Send-document result for %s: success=%t detail=%s", req.Recipient, success, message)

		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		_ = json.NewEncoder(w).Encode(SendMessageResponse{
			Success: success,
			Message: message,
		})
	})

	http.HandleFunc("/api/react", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req ReactRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			logger.Warnf("Invalid react request payload: %v", err)
			return
		}
		if req.ChatJID == "" || req.MessageID == "" || req.SenderJID == "" {
			http.Error(w, "Chat JID, sender JID, and message ID are required", http.StatusBadRequest)
			return
		}

		emoji := strings.TrimSpace(req.Emoji)
		if emoji == "" {
			emoji = "👍"
		}
		logger.Infof(
			"Received request to react; chat=%s sender=%s messageID=%s emoji=%s",
			req.ChatJID,
			req.SenderJID,
			req.MessageID,
			emoji,
		)
		success, message := sendWhatsAppReaction(client, req.ChatJID, req.SenderJID, req.MessageID, emoji, logger)
		logger.Infof("React result for %s: success=%t detail=%s", req.ChatJID, success, message)

		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		_ = json.NewEncoder(w).Encode(SendMessageResponse{
			Success: success,
			Message: message,
		})
	})

	// Handler for downloading media
	http.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			logger.Warnf("Invalid download request payload: %v", err)
			return
		}

		// Validate request
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		logger.Infof("Download request; messageID=%s chatJID=%s", req.MessageID, req.ChatJID)

		// Download the media
		success, mediaType, filename, path, data, err := downloadMedia(client, messageStore, req.MessageID, req.ChatJID, logger)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle download result
		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}
			logger.Warnf("Download failed; messageID=%s chatJID=%s error=%s", req.MessageID, req.ChatJID, errMsg)
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		logger.Infof("Download succeeded; messageID=%s chatJID=%s mediaType=%s filename=%s path=%s bytes=%d", req.MessageID, req.ChatJID, mediaType, filename, path, len(data))

		// Send successful response
		_ = json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:    true,
			Message:    fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename:   filename,
			Path:       path,
			MediaType:  mediaType,
			DataBase64: base64.StdEncoding.EncodeToString(data),
		})
	})

	// Handler: send a contact card (vCard)
	http.HandleFunc("/api/send_contact", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req SendContactRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			logger.Warnf("Invalid contact request payload: %v", err)
			return
		}

		logger.Infof("Send contact request; recipient=%s fullName=%s phone=%s", req.Recipient, req.FullName, req.Phone)

		ok, msg := sendWhatsAppContact(client, req, logger)

		w.Header().Set("Content-Type", "application/json")
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
		}
		_ = json.NewEncoder(w).Encode(SendMessageResponse{
			Success: ok,
			Message: msg,
		})
	})

	http.HandleFunc("/api/resync/history", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		logger.Infof("History resync requested via REST endpoint")
		go requestHistorySync(client, logger) // non-blocking
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"message": "History sync requested",
		})
	})

	// Start the server
	serverAddr := fmt.Sprintf(":%d", port)
	logger.Infof("Starting REST API server on %s...", serverAddr)

	// Run server in a goroutine so it doesn't block
	go func() {
		if err := http.ListenAndServe(serverAddr, nil); err != nil {
			logger.Errorf("REST API server error: %v", err)
		}
	}()
}

func main() {
	zerolog.TimeFieldFormat = time.RFC3339
	zerolog.TimestampFunc = func() time.Time {
		return time.Now().UTC()
	}

	logLevel := strings.ToLower(strings.TrimSpace(os.Getenv("WA_LOG_LEVEL")))
	switch logLevel {
	case "trace":
		zerolog.SetGlobalLevel(zerolog.TraceLevel)
	case "debug":
		zerolog.SetGlobalLevel(zerolog.DebugLevel)
	case "warn":
		zerolog.SetGlobalLevel(zerolog.WarnLevel)
	case "error":
		zerolog.SetGlobalLevel(zerolog.ErrorLevel)
	case "fatal":
		zerolog.SetGlobalLevel(zerolog.FatalLevel)
	default:
		zerolog.SetGlobalLevel(zerolog.InfoLevel)
		logLevel = "info"
	}

	absBase, err := resolveStoreBasePath(storeBasePath)
	if err != nil {
		panic("cannot find store base path")
	}
	logFileBasePath := filepath.Join(absBase, "whatsapp.log")

	logFile, err := os.OpenFile(logFileBasePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open log file %s: %v\n", logFileBasePath, err)
		os.Exit(1)
	}
	defer logFile.Close()

	consoleWriter := zerolog.ConsoleWriter{
		Out:        os.Stdout,
		TimeFormat: time.RFC3339,
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("WA_LOG_NO_COLOR")), "1") {
		consoleWriter.NoColor = true
	}

	fileConsoleWriter := zerolog.ConsoleWriter{
		Out:        logFile,
		TimeFormat: time.RFC3339,
		NoColor:    true,
	}

	multiWriter := zerolog.MultiLevelWriter(consoleWriter, fileConsoleWriter)
	baseLogger := zerolog.New(multiWriter).With().Timestamp().Logger()

	logger := newZerologAdapter(&baseLogger, "Client")
	storeLogger := newZerologAdapter(&baseLogger, "Store")
	restLogger := newZerologAdapter(&baseLogger, "REST")
	logger.Infof("Starting WhatsApp client...")
	logger.Infof("Log level: %s", strings.ToUpper(logLevel))
	logger.Infof("Using store base path: %s", storeBasePath)

	// Create database connection for storing session data
	dbLog := newZerologAdapter(&baseLogger, "Database")

	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(storeBasePath, 0755); err != nil {
		logger.Errorf("Failed to create store directory: %v", err)
		return
	}

	if err != nil {
		logger.Errorf("%v", err)
		return
	}

	sessionDBPath := filepath.Join(absBase, "whatsapp.db")
	logger.Infof("Opening session SQLite database at %s", sessionDBPath)
	container, err := sqlstore.New(context.Background(), "sqlite3", sqliteDSN(sessionDBPath), dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}

	if px := strings.TrimSpace(os.Getenv("WA_PROXY")); px != "" {
		if err := client.SetProxyAddress(px); err != nil {
			logger.Errorf("Invalid WA_PROXY: %v", err)
		} else {
			logger.Infof("Using WA proxy: %s", px)
		}
	}

	go func() {
		client := proxyAwareHTTPClient()
		resp, err := client.Get("https://ipinfo.io/ip")
		if err != nil {
			logger.Warnf("Failed to get external IP (proxy-aware): %v", err)
			return
		}
		defer resp.Body.Close()
		ipBytes, _ := io.ReadAll(resp.Body)
		logger.Infof("Container external (proxy) IP: %s", strings.TrimSpace(string(ipBytes)))
	}()

	// Initialize message store
	messageStore, err := NewMessageStore(storeLogger)
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, v, logger)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySync(client, messageStore, v, logger)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")

		case *events.LoggedOut:
			logger.Warnf("Device logged out, please scan QR code to log in again")
		}
	})

	// Create channel to track connection success
	connected := make(chan bool, 1)

	// Connect to WhatsApp
	if client.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		qrChan, _ := client.GetQRChannel(context.Background())
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}

		// Print QR code for pairing with phone
		for evt := range qrChan {
			if evt.Event == "code" {
				logger.Infof("Scan this QR code with your WhatsApp app:")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
			} else if evt.Event == "success" {
				logger.Infof("QR code scanned successfully")
				connected <- true
				break
			}
		}

		// Wait for connection
		select {
		case <-connected:
			logger.Infof("Successfully connected and authenticated!")
		case <-time.After(3 * time.Minute):
			logger.Errorf("Timeout waiting for QR code scan")
			return
		}
	} else {
		// Already logged in, just connect
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}
		connected <- true
	}

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	if !client.IsConnected() {
		logger.Errorf("Failed to establish stable connection")
		return
	}

	logger.Infof("Connected to WhatsApp! Type 'help' for commands.")

	// Start REST API server
	startRESTServer(client, messageStore, 8080, restLogger)

	// Create a channel to keep the main goroutine alive
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)

	logger.Infof("REST server is running. Press Ctrl+C to disconnect and exit.")

	// Wait for termination signal
	<-exitChan

	logger.Infof("Disconnecting...")
	// Disconnect client
	client.Disconnect()
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger leveledLogger) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" {
		// Chat exists with a name, use that
		logger.Infof("Using existing chat name for %s: %s", chatJID, existingName)
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat
		logger.Infof("Getting name for group: %s", chatJID)

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info
		if name == "" {
			groupInfo, err := client.GetGroupInfo(context.Background(), jid)
			if err == nil && groupInfo.Name != "" {
				name = groupInfo.Name
			} else {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %s", name)
	} else {
		// This is an individual contact
		logger.Infof("Getting name for contact: %s", chatJID)

		// Just use contact info (full name)
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
		if err == nil && contact.FullName != "" {
			name = contact.FullName
		} else if sender != "" {
			// Fallback to sender
			name = sender
		} else {
			// Last fallback to JID
			name = jid.User
		}

		logger.Infof("Using contact name: %s", name)
	}

	return name
}

// Handle history sync events
func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger leveledLogger) {
	logger.Infof("Received history sync event with %d conversations", len(historySync.Data.Conversations))

	syncedCount := 0
	for _, conversation := range historySync.Data.Conversations {
		// Parse JID from the conversation
		if conversation.ID == nil {
			continue
		}

		chatJID := *conversation.ID

		// Try to parse the JID
		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %v", chatJID, err)
			continue
		}

		// Get appropriate chat name by passing the history sync conversation directly
		name := GetChatName(client, messageStore, jid, chatJID, conversation, "", logger)

		// Process messages
		messages := conversation.Messages
		if len(messages) > 0 {
			// Update chat with latest message timestamp
			latestMsg := messages[0]
			if latestMsg == nil || latestMsg.Message == nil {
				continue
			}

			// Get timestamp from message info
			timestamp := time.Time{}
			if ts := latestMsg.Message.GetMessageTimestamp(); ts != 0 {
				timestamp = time.Unix(int64(ts), 0)
			} else {
				continue
			}

			messageStore.StoreChat(chatJID, name, timestamp)

			// Store messages
			for _, msg := range messages {
				if msg == nil || msg.Message == nil {
					continue
				}

				// Extract text content, including a media caption.
				var content string
				if msg.Message.Message != nil {
					content = extractTextContent(msg.Message.Message)
				}

				// Extract media info
				var mediaType, filename, url string
				var mediaKey, fileSHA256, fileEncSHA256 []byte
				var fileLength uint64

				if msg.Message.Message != nil {
					mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength = extractMediaInfo(msg.Message.Message)
				}

				// Log the message content for debugging
				logger.Infof("Message content: %v, Media Type: %v", content, mediaType)

				// Skip messages with no content and no media
				if content == "" && mediaType == "" {
					continue
				}

				// Determine sender
				var sender string
				isFromMe := false
				if msg.Message.Key != nil {
					if msg.Message.Key.FromMe != nil {
						isFromMe = *msg.Message.Key.FromMe
					}
					if !isFromMe && msg.Message.Key.Participant != nil && *msg.Message.Key.Participant != "" {
						sender = *msg.Message.Key.Participant
					} else if isFromMe {
						sender = client.Store.ID.User
					} else {
						sender = jid.User
					}
				} else {
					sender = jid.User
				}

				// Store message
				msgID := ""
				if msg.Message.Key != nil && msg.Message.Key.ID != nil {
					msgID = *msg.Message.Key.ID
				}

				// Get message timestamp
				timestamp := time.Time{}
				if ts := msg.Message.GetMessageTimestamp(); ts != 0 {
					timestamp = time.Unix(int64(ts), 0)
				} else {
					continue
				}

				err = messageStore.StoreMessage(
					msgID,
					chatJID,
					sender,
					content,
					timestamp,
					isFromMe,
					mediaType,
					filename,
					url,
					mediaKey,
					fileSHA256,
					fileEncSHA256,
					fileLength,
				)
				if err != nil {
					logger.Warnf("Failed to store history message: %v", err)
				} else {
					syncedCount++
					// Log successful message storage
					if mediaType != "" {
						logger.Infof("Stored message: [%s] %s -> %s: [%s: %s] %s",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, mediaType, filename, content)
					} else {
						logger.Infof("Stored message: [%s] %s -> %s: %s",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, content)
					}
				}
			}
		}
	}

	logger.Infof("History sync complete. Stored %d messages.", syncedCount)
}

// Request history sync from the server
func requestHistorySync(client *whatsmeow.Client, logger leveledLogger) {
	if client == nil {
		logger.Warnf("History sync request ignored: client not initialized")
		return
	}

	if !client.IsConnected() {
		logger.Warnf("History sync request ignored: client not connected")
		return
	}

	if client.Store.ID == nil {
		logger.Warnf("History sync request ignored: client not logged in")
		return
	}

	// Build and send a history sync request
	historyMsg := client.BuildHistorySyncRequest(nil, 100)
	if historyMsg == nil {
		logger.Errorf("Failed to build history sync request")
		return
	}

	_, err := client.SendMessage(context.Background(), types.JID{
		Server: "s.whatsapp.net",
		User:   "status",
	}, historyMsg)

	if err != nil {
		logger.Errorf("Failed to request history sync: %v", err)
	} else {
		logger.Infof("History sync requested; waiting for server response")
	}
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file
func analyzeOggOpus(data []byte, logger leveledLogger) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Parse Ogg pages to find the last page with a valid granule position
	var lastGranule uint64
	var sampleRate uint32 = 48000 // Default Opus sample rate
	var preSkip uint16 = 0
	var foundOpusHead bool

	// Scan through the file looking for Ogg pages
	for i := 0; i < len(data); {
		// Check if we have enough data to read Ogg page header
		if i+27 >= len(data) {
			break
		}

		// Verify Ogg page signature
		if string(data[i:i+4]) != "OggS" {
			// Skip until next potential page
			i++
			continue
		}

		// Extract header fields
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		// Extract segment table
		if i+27+numSegments >= len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		// Calculate page size
		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}

		// Check if we're looking at an OpusHead packet (should be in first few pages)
		if !foundOpusHead && pageSeqNum <= 1 {
			// Look for "OpusHead" marker in this page
			pageData := data[i : i+pageSize]
			headPos := bytes.Index(pageData, []byte("OpusHead"))
			if headPos >= 0 && headPos+12 < len(pageData) {
				// Found OpusHead, extract sample rate and pre-skip
				// OpusHead format: Magic(8) + Version(1) + Channels(1) + PreSkip(2) + SampleRate(4) + ...
				headPos += 8 // Skip "OpusHead" marker
				// PreSkip is 2 bytes at offset 10
				if headPos+12 <= len(pageData) {
					preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
					sampleRate = binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
					foundOpusHead = true
					logger.Infof("Found OpusHead: sampleRate=%d, preSkip=%d", sampleRate, preSkip)
				}
			}
		}

		// Keep track of last valid granule position
		if granulePos != 0 {
			lastGranule = granulePos
		}

		// Move to next page
		i += pageSize
	}

	if !foundOpusHead {
		logger.Warnf("OpusHead not found, using default values")
	}

	// Calculate duration based on granule position
	if lastGranule > 0 {
		// Formula for duration: (lastGranule - preSkip) / sampleRate
		durationSeconds := float64(lastGranule-uint64(preSkip)) / float64(sampleRate)
		duration = uint32(math.Ceil(durationSeconds))
		logger.Infof("Calculated Opus duration from granule: %f seconds (lastGranule=%d)", durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		logger.Warnf("No valid granule position found, using estimation")
		durationEstimate := float64(len(data)) / 2000.0 // Very rough approximation
		duration = uint32(durationEstimate)
	}

	// Make sure we have a reasonable duration (at least 1 second, at most 300 seconds)
	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	// Generate waveform
	waveform = placeholderWaveform(duration)

	logger.Infof("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes",
		len(data), duration, len(waveform))

	return duration, waveform, nil
}

// min returns the smaller of x or y
func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}

// placeholderWaveform generates a synthetic waveform for WhatsApp voice messages
// that appears natural with some variability based on the duration
func placeholderWaveform(duration uint32) []byte {
	// WhatsApp expects a 64-byte waveform for voice messages
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	// Seed the random number generator for consistent results with the same duration
	rand.Seed(int64(duration))

	// Create a more natural looking waveform with some patterns and variability
	// rather than completely random values

	// Base amplitude and frequency - longer messages get faster frequency
	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		// Position in the waveform (normalized 0-1)
		pos := float64(i) / float64(waveformLength)

		// Create a wave pattern with some randomness
		// Use multiple sine waves of different frequencies for more natural look
		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		// Add some randomness to make it look more natural
		val += (rand.Float64() - 0.5) * 15

		// Add some fade-in and fade-out effects
		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		// Center around 50 (typical voice baseline)
		val = val + 50

		// Ensure values stay within WhatsApp's expected range (0-100)
		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}

var httpClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{
		// Force no-proxy for internal app-to-app calls regardless of env
		Proxy: nil,
		// Shorter than Timeout, so an address that does not answer counts as never arrived.
		DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
	},
}

// postJSON posts to Leadgen, and tries again until giveUp while its API cannot be reached.
func postJSON(path string, payload any, giveUp time.Time) error {
	appURL := os.Getenv("APP_URL")
	if appURL == "" {
		appURL = "http://agent:8001" // default for docker compose service
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	for {
		err := postOnce(strings.TrimRight(appURL, "/")+path, body)
		if err == nil {
			return nil
		}
		if !neverArrived(err) || time.Now().After(giveUp) {
			return fmt.Errorf("failed to POST %s: %w", path, err)
		}
		time.Sleep(webhookRetryEvery)
	}
}

func postOnce(url string, body []byte) error {
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	// // optional: HMAC signing
	// secret := os.Getenv("APP_WEBHOOK_SECRET")
	// if secret != "" {
	// 	mac := hmac.New(sha256.New, []byte(secret))
	// 	mac.Write(body)
	// 	sig := hex.EncodeToString(mac.Sum(nil))
	// 	req.Header.Set("X-WA-Signature", sig)
	// }

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// neverArrived is true when no connection was made. After any other error Leadgen may have the message
// already, and a second copy would run its command twice.
func neverArrived(err error) bool {
	var failed *net.OpError
	return errors.As(err, &failed) && failed.Op == "dial"
}

var nonDigit = regexp.MustCompile(`\D+`)

func buildVCard(fullName, phone, org, title, email string) string {
	// normalize for waid (digits only) and display phone (ensure leading +)
	waid := nonDigit.ReplaceAllString(phone, "") // e.g. "+6012-8081725" -> "60128081725"
	display := phone
	if !strings.HasPrefix(display, "+") {
		display = "+" + display
	}

	lines := []string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		fmt.Sprintf("FN:%s", fullName),
		fmt.Sprintf("TEL;TYPE=CELL;waid=%s:%s", waid, display),
	}
	if org != "" {
		lines = append(lines, fmt.Sprintf("ORG:%s", org))
	}
	if title != "" {
		lines = append(lines, fmt.Sprintf("TITLE:%s", title))
	}
	if email != "" {
		lines = append(lines, fmt.Sprintf("EMAIL;TYPE=INTERNET:%s", email))
	}
	lines = append(lines, "END:VCARD")
	return strings.Join(lines, "\n")
}

// Send a single contact card
func sendWhatsAppContact(client *whatsmeow.Client, req SendContactRequest, logger leveledLogger) (bool, string) {
	if !client.IsConnected() {
		logger.Warnf("Cannot send contact to %s: client not connected", req.Recipient)
		return false, "Not connected to WhatsApp"
	}

	jid, err := parseRecipientJID(req.Recipient)
	if err != nil {
		logger.Errorf("Invalid contact recipient %s: %v", req.Recipient, err)
		return false, fmt.Sprintf("Invalid recipient: %v", err)
	}
	if req.FullName == "" || req.Phone == "" {
		logger.Warnf("Incomplete contact payload for %s", req.Recipient)
		return false, "full_name and phone are required"
	}

	vcard := buildVCard(req.FullName, req.Phone, req.Org, req.Title, req.Email)

	msg := &waProto.Message{
		ContactMessage: &waProto.ContactMessage{
			DisplayName: proto.String(req.FullName),
			Vcard:       proto.String(vcard),
		},
	}

	resp, err := client.SendMessage(context.Background(), jid, msg)
	if err != nil {
		logger.Errorf("Failed to send contact to %s: %v", jid.String(), err)
		return false, fmt.Sprintf("Error sending contact: %v", err)
	}

	logger.Infof("Contact sent to %s: %+v", jid.String(), resp)
	return true, "Contact card sent"
}
