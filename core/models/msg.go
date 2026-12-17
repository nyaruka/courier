package models

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gomodule/redigo/redis"
	filetype "github.com/h2non/filetype"
	"github.com/lib/pq"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/courier/v26/utils"
	"github.com/nyaruka/gocommon/dates"
	"github.com/nyaruka/gocommon/dbutil"
	"github.com/nyaruka/gocommon/i18n"
	"github.com/nyaruka/gocommon/queues"
	"github.com/nyaruka/gocommon/svclogs"
	"github.com/nyaruka/gocommon/urns"
	"github.com/nyaruka/gocommon/uuids"
	"github.com/nyaruka/null/v3"
	"github.com/vinovest/sqlx"
)

// MsgUUID is the UUID of a message which has been received
type MsgUUID uuids.UUID

// MsgStatus is the status of a message
type MsgStatus string

// Possible values for MsgStatus
const (
	MsgStatusPending   MsgStatus = "P"
	MsgStatusQueued    MsgStatus = "Q"
	MsgStatusWired     MsgStatus = "W"
	MsgStatusSent      MsgStatus = "S"
	MsgStatusDelivered MsgStatus = "D"
	MsgStatusRead      MsgStatus = "R"
	MsgStatusErrored   MsgStatus = "E"
	MsgStatusFailed    MsgStatus = "F"
)

// MsgDirection is the direction of a message
type MsgDirection string

// Possible values for MsgDirection
const (
	MsgIncoming MsgDirection = "I"
	MsgOutgoing MsgDirection = "O"
)

// MsgVisibility is the visibility of a message
type MsgVisibility string

// Possible values for MsgVisibility
const (
	MsgVisible  MsgVisibility = "V"
	MsgDeleted  MsgVisibility = "D"
	MsgArchived MsgVisibility = "A"
)

// MsgIn is an incoming message as created by a handler, and is also what we marshal to spool files when the
// database is down. It doesn't carry any database ids - those are resolved when it's written.
type MsgIn struct {
	UUID_        MsgUUID        `json:"uuid"`
	ChannelUUID_ ChannelUUID    `json:"channel_uuid"`
	URN_         urns.URN       `json:"urn"`
	Text_        string         `json:"text"`
	Attachments_ []string       `json:"attachments,omitempty"`
	ExternalID_  string         `json:"external_id,omitempty"`
	CreatedOn_   time.Time      `json:"created_on"`
	ReceivedOn_  *time.Time     `json:"received_on,omitempty"`
	LogUUIDs     []svclogs.UUID `json:"log_uuids"`

	// optional extras set by handlers, used to update the contact or passed to mailroom for handling
	ContactName_   string            `json:"contact_name,omitempty"`
	URNAuthTokens_ map[string]string `json:"auth_tokens,omitempty"`
	OtherURNs_     []urns.URN        `json:"other_urns,omitempty"` // other URNs the sender is known by
	Payload_       json.RawMessage   `json:"payload,omitempty"`

	Channel_   *Channel `json:"-"`
	Duplicate_ bool     `json:"-"`
}

// NewIncomingMsg creates a new incoming message
func NewIncomingMsg(channel *Channel, urn urns.URN, text string, extID string, clog *ChannelLog) *MsgIn {
	now := dates.Now()

	return &MsgIn{
		UUID_:        MsgUUID(uuids.NewV7()),
		ChannelUUID_: channel.UUID(),
		URN_:         urns.URN(dbutil.ToValidUTF8(string(urn))), // strip out invalid UTF8 and NULL chars
		Text_:        dbutil.ToValidUTF8(text),
		ExternalID_:  dbutil.ToValidUTF8(extID),
		CreatedOn_:   now,
		ReceivedOn_:  &now,
		LogUUIDs:     []svclogs.UUID{clog.UUID},

		Channel_: channel,
	}
}

func (m *MsgIn) EventUUID() uuids.UUID  { return uuids.UUID(m.UUID_) }
func (m *MsgIn) UUID() MsgUUID          { return m.UUID_ }
func (m *MsgIn) ExternalID() string     { return m.ExternalID_ }
func (m *MsgIn) Text() string           { return m.Text_ }
func (m *MsgIn) Attachments() []string  { return m.Attachments_ }
func (m *MsgIn) ReceivedOn() *time.Time { return m.ReceivedOn_ }
func (m *MsgIn) URN() urns.URN          { return m.URN_ }
func (m *MsgIn) Channel() *Channel      { return m.Channel_ }

func (m *MsgIn) WithAttachment(url string) *MsgIn {
	m.Attachments_ = append(m.Attachments_, url)
	return m
}
func (m *MsgIn) WithContactName(name string) *MsgIn { m.ContactName_ = name; return m }
func (m *MsgIn) WithURNAuthTokens(tokens map[string]string) *MsgIn {
	m.URNAuthTokens_ = tokens
	return m
}
func (m *MsgIn) WithReceivedOn(date time.Time) *MsgIn { m.ReceivedOn_ = &date; return m }

// WithOtherURN adds a URN the sender is also known by, e.g. a WhatsApp business-scoped user ID on a message from a
// phone number, to be added to their contact if nobody else owns it
func (m *MsgIn) WithOtherURN(urn urns.URN) *MsgIn {
	m.OtherURNs_ = append(m.OtherURNs_, urn)
	return m
}
func (m *MsgIn) WithPayload(payload json.RawMessage) *MsgIn { m.Payload_ = payload; return m }

// dbMsgIn is the database representation of an incoming message
type dbMsgIn struct {
	OrgID              OrgID          `db:"org_id"`
	UUID               MsgUUID        `db:"uuid"`
	Text               string         `db:"text"`
	Attachments        pq.StringArray `db:"attachments"`
	ExternalIdentifier null.String    `db:"external_identifier"`
	ChannelID          ChannelID      `db:"channel_id"`
	ContactID          ContactID      `db:"contact_id"`
	ContactURNID       ContactURNID   `db:"contact_urn_id"`
	CreatedOn          time.Time      `db:"created_on"`
	SentOn             *time.Time     `db:"sent_on"`
	LogUUIDs           pq.StringArray `db:"log_uuids"`
}

// incoming messages are created pending (folder 'P') - mailroom moves them to the inbox or handled folder when it
// handles them, and courier never writes those folders itself
const sqlInsertIncomingMsg = `
INSERT INTO
	msgs_msg(org_id, uuid, direction, text, attachments, msg_type, msg_count, error_count, high_priority, status, is_android,
             visibility, folder, external_identifier, channel_id, contact_id, contact_urn_id, created_on, modified_on, sent_on, log_uuids)
    VALUES(:org_id, :uuid, 'I', :text, :attachments, 'T', 1, 0, FALSE, 'P', FALSE,
             'V', 'P', :external_identifier, :channel_id, :contact_id, :contact_urn_id, :created_on, :created_on, :sent_on, :log_uuids)`

func logUUIDsArray(uuids []svclogs.UUID) pq.StringArray {
	a := make(pq.StringArray, len(uuids))
	for i := range uuids {
		a[i] = string(uuids[i])
	}
	return a
}

// InsertIncomingMsg inserts the passed in incoming message into the database
func InsertIncomingMsg(ctx context.Context, db *sqlx.DB, m *MsgIn, contact *Contact) error {
	row := &dbMsgIn{
		OrgID:              m.Channel_.OrgID(),
		UUID:               m.UUID_,
		Text:               m.Text_,
		Attachments:        pq.StringArray(m.Attachments_),
		ExternalIdentifier: null.String(m.ExternalID_),
		ChannelID:          m.Channel_.ID(),
		ContactID:          contact.ID_,
		ContactURNID:       contact.URNID_,
		CreatedOn:          m.CreatedOn_,
		SentOn:             m.ReceivedOn_,
		LogUUIDs:           logUUIDsArray(m.LogUUIDs),
	}

	_, err := db.NamedExecContext(ctx, sqlInsertIncomingMsg, row)
	return err
}

// IncomingMsgCheck is called before a received message is written. It can mark the message as a duplicate of one
// already received, which is then reported as such rather than written again, or refuse it by returning a
// LimitReachedError - which callers treat like a refused contact creation: reported rather than retried, and to be
// recorded on the channel log so that the workspace can see it. The default detects duplicates. Deployments can
// replace it to apply their own policies as well, e.g. from main before starting the service.
var IncomingMsgCheck = CheckDuplicateMsg

// CheckDuplicateMsg is the default incoming message check: it marks the given message as a duplicate if it's one
// we've already received, giving it the original's UUID.
func CheckDuplicateMsg(ctx context.Context, rt *runtime.Runtime, m *MsgIn, clog *ChannelLog) error {
	if prevUUID := checkMsgAlreadyReceived(ctx, rt, m); prevUUID != "" {
		m.UUID_ = prevUUID
		m.Duplicate_ = true
	}
	return nil
}

// WriteMsg writes the passed in incoming message to the database, or spools it if the database is unavailable. A
// message the incoming message check marks as a duplicate isn't written again, and one it refuses - or one from a
// new contact in a workspace at its contact limit - is neither written nor spooled, and a LimitReachedError is
// returned.
func WriteMsg(ctx context.Context, rt *runtime.Runtime, msg *MsgIn, clog *ChannelLog) error {
	if err := IncomingMsgCheck(ctx, rt, msg, clog); err != nil {
		return err
	}
	if msg.Duplicate_ {
		return nil
	}

	timeout, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	if err := writeMsg(timeout, rt, msg, clog); err != nil {
		return err
	}

	recordMsgReceived(ctx, rt, msg)

	return nil
}

func writeMsg(ctx context.Context, rt *runtime.Runtime, m *MsgIn, clog *ChannelLog) error {
	channel := m.Channel()

	// check for data: attachment URLs which need to be fetched now - fetching of other URLs can be deferred until
	// message handling and performed by calling the /ci/attachment/fetch endpoint
	for i, attURL := range m.Attachments_ {
		if strings.HasPrefix(attURL, "data:") {
			attData, err := base64.StdEncoding.DecodeString(attURL[5:])
			if err != nil {
				clog.Error(ErrorAttachmentNotDecodable())
				return fmt.Errorf("unable to decode attachment data: %w", err)
			}

			var contentType, extension string
			fileType, _ := filetype.Match(attData[:min(len(attData), 300)])
			if fileType != filetype.Unknown {
				contentType = fileType.MIME.Value
				extension = fileType.Extension
			} else {
				contentType = "application/octet-stream"
				extension = "bin"
			}

			newURL, err := SaveAttachment(ctx, rt, channel, contentType, attData, extension)
			if err != nil {
				return err
			}
			m.Attachments_[i] = fmt.Sprintf("%s:%s", contentType, newURL)
		}
	}

	if err := writeAndQueueMsg(ctx, rt, m, clog); err != nil {
		// a message from a new contact in a workspace at its contact limit can't be written now and won't be
		// able to be written later either, so it isn't spooled - the caller decides what to tell the provider
		if isLimitReached(err) {
			return err
		}

		// if we failed, log and write to spool
		slog.Error("error writing to db", "error", err, "msg", m.UUID())

		if err := msgSpool.Add([]*MsgIn{m}); err != nil {
			return fmt.Errorf("error writing msg to spool: %w", err)
		}
		return nil
	}
	return nil
}

// writes the given message to the database and queues it to mailroom, treating a duplicate as already written
func writeAndQueueMsg(ctx context.Context, rt *runtime.Runtime, m *MsgIn, clog *ChannelLog) error {
	contact, err := writeMsgToDB(ctx, rt, m, clog)
	if err != nil {
		if dbutil.IsUniqueViolation(err) {
			slog.Warn("duplicate incoming message detected, ignoring", "msg", m.UUID())
			return nil
		}
		return err
	}

	rc := rt.VK.Get()
	defer rc.Close()

	if err := queueMsgHandling(ctx, rc, contact, m); err != nil {
		slog.Error("error queueing msg handling", "error", err, "msg", m.UUID_, "contact", contact.ID_)
	}
	return nil
}

func writeMsgToDB(ctx context.Context, rt *runtime.Runtime, m *MsgIn, clog *ChannelLog) (*Contact, error) {
	contact, err := contactForMsg(ctx, rt, m, clog)

	if err != nil {
		// our db is down, write to the spool, we will write/queue this later
		return nil, fmt.Errorf("error getting contact for message: %w", err)
	}

	if err := InsertIncomingMsg(ctx, rt.DB, m, contact); err != nil {
		return nil, fmt.Errorf("error inserting message: %w", err)
	}

	incrementMsgTallies(ctx, rt, m)

	return contact, nil
}

// counts the given inserted message on its channel and workspace for its day, logging rather than failing on errors
// since the message has already been written
func incrementMsgTallies(ctx context.Context, rt *runtime.Runtime, m *MsgIn) {
	vc := rt.VK.Get()
	defer vc.Close()

	orgID := m.Channel_.OrgID()
	amounts := map[string]int64{
		dailyChannelTally(m.Channel_.ID(), "text:in", m.CreatedOn_): 1,
		dailyOrgTally(orgID, "msgs/text:in", m.CreatedOn_):          1,
	}

	if err := rt.Tallies.Increment(ctx, vc, amounts); err != nil {
		slog.Error("error incrementing msg tallies", "error", err, "msg", m.UUID_)
	}
}

// dailyOrgTally returns the tally field for the given org's total of scope on the UTC day of t, in the form the
// tallies flusher in mailroom parses, e.g. O123|msgs/text:in@2025-05-04
func dailyOrgTally(orgID OrgID, scope string, t time.Time) string {
	return fmt.Sprintf("O%d|%s@%s", orgID, scope, t.UTC().Format(time.DateOnly))
}

// flushMsgs is the flush function for the msg spool - it retries writing spooled msgs to the database, returning
// those that fail again so they're respooled
func flushMsgs(ctx context.Context, rt *runtime.Runtime, batch []*MsgIn) ([]*MsgIn, error) {
	var failed []*MsgIn

	for _, m := range batch {
		ctx, cancel := context.WithTimeout(ctx, time.Second*30)
		err := flushMsg(ctx, rt, m)
		cancel()

		if err != nil {
			slog.Error("error flushing spooled msg", "error", err, "msg", m.UUID())
			failed = append(failed, m)
		}
	}

	return failed, nil
}

func flushMsg(ctx context.Context, rt *runtime.Runtime, m *MsgIn) error {
	// look up our channel
	channel, err := GetChannel(ctx, AnyChannelType, m.ChannelUUID_)
	if err != nil {
		return err
	}
	m.Channel_ = channel

	// create log tho it won't be written
	clog := NewChannelLog(ChannelLogTypeReceive, channel, nil, nil)

	if err := writeAndQueueMsg(ctx, rt, m, clog); err != nil {
		if isLimitReached(err) {
			// the workspace filled up while this was spooled, and retrying won't help
			slog.Warn("dropping spooled msg from new contact in workspace at contact limit", "msg", m.UUID())
			return nil
		}
		return err // fail? oh well, we'll try again later
	}
	return nil
}

func msgHash(m *MsgIn) string {
	hash := sha1.Sum([]byte(m.Text_ + "|" + strings.Join(m.Attachments_, "|")))
	return hex.EncodeToString(hash[:])
}

// receivedExtIDKey is the dedupe key for a message received with an external ID
func receivedExtIDKey(ch *Channel, urn urns.URN, extID string) string {
	return fmt.Sprintf("%s|%s|%s", ch.UUID(), urn.Identity(), extID)
}

// receivedMsgKey is the dedupe key for messages received without an external ID, cleared when we send to that URN
func receivedMsgKey(ch *Channel, urn urns.URN) string {
	return fmt.Sprintf("%s|%s", ch.UUID(), urn.Identity())
}

// checks to see if this message has already been received and if so returns its UUID
func checkMsgAlreadyReceived(ctx context.Context, rt *runtime.Runtime, m *MsgIn) MsgUUID {
	rc := rt.VK.Get()
	defer rc.Close()

	// if we have an external id use that
	if m.ExternalID_ != "" {
		fingerprint := receivedExtIDKey(m.Channel(), m.URN(), m.ExternalID())

		if uuid, _ := receivedExternalIDs.Get(ctx, rc, fingerprint); uuid != "" {
			return MsgUUID(uuid)
		}
	} else {
		// otherwise de-dup based on text received from that channel+urn since last send
		fingerprint := receivedMsgKey(m.Channel(), m.URN())

		if uuidAndHash, _ := receivedMsgs.Get(ctx, rc, fingerprint); uuidAndHash != "" {
			prevUUID := uuidAndHash[:36]
			prevHash := uuidAndHash[37:]

			// if it is the same hash, return the UUID
			if prevHash == msgHash(m) {
				return MsgUUID(prevUUID)
			}
		}
	}

	return ""
}

// records that the given message has been received and written to the database
func recordMsgReceived(ctx context.Context, rt *runtime.Runtime, m *MsgIn) {
	rc := rt.VK.Get()
	defer rc.Close()

	if m.ExternalID_ != "" {
		fingerprint := receivedExtIDKey(m.Channel(), m.URN(), m.ExternalID())

		if err := receivedExternalIDs.Set(ctx, rc, fingerprint, string(m.UUID())); err != nil {
			slog.Error("error recording received external id", "msg", m.UUID(), "error", err)
		}
	} else {
		fingerprint := receivedMsgKey(m.Channel(), m.URN())

		if err := receivedMsgs.Set(ctx, rc, fingerprint, fmt.Sprintf("%s|%s", m.UUID(), msgHash(m))); err != nil {
			slog.Error("error recording received msg", "msg", m.UUID(), "error", err)
		}
	}
}

// clearMsgSeen clears our seen incoming messages for the passed in channel and URN
func clearMsgSeen(ctx context.Context, vc redis.Conn, m *MsgOut) {
	fingerprint := receivedMsgKey(m.Channel(), m.URN())

	if err := receivedMsgs.Del(ctx, vc, fingerprint); err != nil {
		slog.Error("error clearing received msgs", "urn", m.URN().Identity(), "error", err)
	}
}

// DeleteMsgByExternalID resolves a message external id and queues a task to mailroom to delete it
func DeleteMsgByExternalID(ctx context.Context, rt *runtime.Runtime, channel *Channel, externalID string) error {
	row := rt.DB.QueryRowContext(ctx, `SELECT uuid, contact_id FROM msgs_msg WHERE channel_id = $1 AND external_identifier = $2 AND direction = 'I'`, channel.ID(), externalID)

	var msgUUID MsgUUID
	var contactID ContactID
	if err := row.Scan(&msgUUID, &contactID); err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("error querying deleted msg: %w", err)
	}

	if msgUUID != "" && contactID != NilContactID {
		rc := rt.VK.Get()
		defer rc.Close()

		if err := queueMsgDeleted(ctx, rc, channel, msgUUID, contactID); err != nil {
			return fmt.Errorf("error queuing message deleted task: %w", err)
		}
	}

	return nil
}

type MsgOrigin string

const (
	MsgOriginFlow      MsgOrigin = "flow"
	MsgOriginBroadcast MsgOrigin = "broadcast"
	MsgOriginTicket    MsgOrigin = "ticket"
	MsgOriginChat      MsgOrigin = "chat"
)

const (
	QuickReplyTypeText     = "text"
	QuickReplyTypeLocation = "location"
	QuickReplyTypeForm     = "form"
	QuickReplyTypeURL      = "url"
)

type QuickReply struct {
	Type  string `json:"type"            validate:"required"`
	Text  string `json:"text,omitempty"`
	Extra string `json:"extra,omitempty"`
}

// RequiresExtra returns whether quick replies of this type need an extra value - a form ID or a URL - to be sendable
func (qr QuickReply) RequiresExtra() bool {
	return qr.Type == QuickReplyTypeForm || qr.Type == QuickReplyTypeURL
}

func (qr QuickReply) GetText() string {
	if qr.Type == QuickReplyTypeLocation && qr.Text == "" {
		return "Send Location"
	}
	if qr.Type == QuickReplyTypeForm && qr.Text == "" {
		return "Open Form"
	}
	if qr.Type == QuickReplyTypeURL && qr.Text == "" {
		return "Open Link"
	}
	return qr.Text
}

// ContactReference is information about a contact provided on queued outgoing messages
type ContactReference struct {
	ID         ContactID   `json:"id"   validate:"required"`      // for creating session timeout fires in Postgres
	UUID       ContactUUID `json:"uuid" validate:"uuid,required"` // for creating status updates in DynamoDB
	LastSeenOn *time.Time  `json:"last_seen_on,omitempty"`
	OtherURNs  []urns.URN  `json:"other_urns,omitempty"` // contact's URNs other than the one used for this message
	Email      string      `json:"email,omitempty"`
}

// HasOtherURN returns true if the contact has the given URN in their OtherURNs list
func (c *ContactReference) HasOtherURN(urn urns.URN) bool {
	return slices.ContainsFunc(c.OtherURNs, func(u urns.URN) bool { return u.Identity() == urn.Identity() })
}

// FlowReference is a reference to a flow on a queued outgoing message
type FlowReference struct {
	UUID string `json:"uuid" validate:"uuid"`
	Name string `json:"name"`
}

type TemplatingVariable struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type Templating struct {
	Template struct {
		UUID string `json:"uuid" validate:"uuid,required"`
		Name string `json:"name" validate:"required"`
	} `json:"template" validate:"required"`
	Namespace  string `json:"namespace"`
	Components []struct {
		Type      string         `json:"type"`
		Name      string         `json:"name"`
		Variables map[string]int `json:"variables"`
	} `json:"components"`
	Variables  []TemplatingVariable `json:"variables"`
	Language   string               `json:"language"`
	ExternalID string               `json:"external_id"`
}

type Session struct {
	UUID       string `json:"uuid"        validate:"uuid,required"`
	Status     string `json:"status"`
	SprintUUID string `json:"sprint_uuid" validate:"omitempty,uuid"`
	Timeout    int    `json:"timeout"`
}

type MsgOut struct {
	OrgID_                OrgID             `json:"org_id"         validate:"required"`
	UUID_                 MsgUUID           `json:"uuid"           validate:"required"`
	Contact_              *ContactReference `json:"contact"        validate:"required"`
	HighPriority_         bool              `json:"high_priority"`
	Text_                 string            `json:"text"`
	Attachments_          []string          `json:"attachments"`
	QuickReplies_         []QuickReply      `json:"quick_replies"`
	Locale_               i18n.Locale       `json:"locale"`
	Templating_           *Templating       `json:"templating"`
	CreatedOn_            time.Time         `json:"created_on"     validate:"required"`
	ChannelUUID_          ChannelUUID       `json:"channel_uuid"   validate:"required"`
	URN_                  urns.URN          `json:"urn"            validate:"required"`
	URNAuth_              string            `json:"urn_auth"`
	ResponseToExternalID_ string            `json:"response_to_external_id"`
	IsResend_             bool              `json:"is_resend"`
	Flow_                 *FlowReference    `json:"flow"`
	UserID_               UserID            `json:"user_id"`
	Origin_               MsgOrigin         `json:"origin"         validate:"required"`
	Session_              *Session          `json:"session"`

	// set when popped from the queue rather than unmarshaled
	Channel_    *Channel       `json:"-"`
	QueueOwner_ queues.OwnerID `json:"-"`
	queued      []byte         // as popped, so it can be put back as it was
}

func (m *MsgOut) UUID() MsgUUID                { return m.UUID_ }
func (m *MsgOut) Channel() *Channel            { return m.Channel_ }
func (m *MsgOut) Contact() *ContactReference   { return m.Contact_ }
func (m *MsgOut) Text() string                 { return m.Text_ }
func (m *MsgOut) Attachments() []string        { return m.Attachments_ }
func (m *MsgOut) URN() urns.URN                { return m.URN_ }
func (m *MsgOut) QuickReplies() []QuickReply   { return m.QuickReplies_ }
func (m *MsgOut) Locale() i18n.Locale          { return m.Locale_ }
func (m *MsgOut) Templating() *Templating      { return m.Templating_ }
func (m *MsgOut) URNAuth() string              { return m.URNAuth_ }
func (m *MsgOut) Origin() MsgOrigin            { return m.Origin_ }
func (m *MsgOut) ResponseToExternalID() string { return m.ResponseToExternalID_ }
func (m *MsgOut) IsResend() bool               { return m.IsResend_ }
func (m *MsgOut) Flow() *FlowReference         { return m.Flow_ }
func (m *MsgOut) UserID() UserID               { return m.UserID_ }
func (m *MsgOut) Session() *Session            { return m.Session_ }
func (m *MsgOut) HighPriority() bool           { return m.HighPriority_ }

const maxDropsPerPop = 100

// PopNextOutgoingMsg pops the next message that needs to be sent, callers should call OnSendComplete with the
// returned message when they have dealt with the message (regardless of whether it was sent or not)
func PopNextOutgoingMsg(ctx context.Context, rt *runtime.Runtime) (*MsgOut, error) {
	vc := rt.VK.Get()
	defer vc.Close()

	markComplete := func(owner queues.OwnerID) {
		// nothing was sent so nothing was used of the channel's throughput
		if err := markQueueDone(ctx, vc, owner, 0); err != nil {
			slog.Error("error marking queue task complete", "error", err)
		}
	}

	// bounded so a large backlog of drops can't outlast the caller's context, and gets handed back to the caller's
	// loop instead, which also checks for shutdown
	for range maxDropsPerPop {
		owner, msgJSON, err := MsgQueue.Pop(ctx, vc)
		if err != nil {
			return nil, err
		}

		if owner == "" {
			return nil, nil
		}

		msg := &MsgOut{}
		if err := json.Unmarshal(msgJSON, msg); err != nil {
			markComplete(owner)
			return nil, fmt.Errorf("unable to unmarshal message: %s: %w", string(msgJSON), err)
		}

		if err := utils.Validate(msg); err != nil {
			markComplete(owner)
			return nil, fmt.Errorf("queued message failed validation: %s: %w", string(msgJSON), err)
		}

		channel, err := GetChannel(ctx, AnyChannelType, msg.ChannelUUID_)
		if errors.Is(err, ErrChannelNotFound) {
			// the channel was removed or its workspace suspended after the message was queued, which is expected
			// rather than an error - and a suspension can leave a whole backlog of these to get through
			markComplete(owner)
			slog.Info("dropping queued message for missing channel", "msg", msg.UUID_, "channel", msg.ChannelUUID_)
			continue
		}
		if err != nil {
			markComplete(owner)
			return nil, err
		}

		msg.Channel_ = channel
		msg.QueueOwner_ = owner
		msg.queued = msgJSON

		// clear out our seen incoming messages
		clearMsgSeen(ctx, vc, msg)

		return msg, nil
	}

	return nil, nil
}

// WasMsgSent returns whether we think the passed in message was already sent - used as a failsafe against double
// sending messages (say if they were double queued)
func WasMsgSent(ctx context.Context, rt *runtime.Runtime, uuid MsgUUID) (bool, error) {
	rc := rt.VK.Get()
	defer rc.Close()

	return sentMsgs.IsMember(ctx, rc, string(uuid))
}

// ClearMsgSent clears any internal status that a message was previously sent - used in the case where a message is
// being forced in being resent by a user
func ClearMsgSent(ctx context.Context, rt *runtime.Runtime, uuid MsgUUID) error {
	rc := rt.VK.Get()
	defer rc.Close()

	return sentMsgs.Rem(ctx, rc, string(uuid))
}

// markQueueDone gets its own context because the caller's may already be used up, and a Done that never happens
// leaves the owner's in-flight count permanently one too high
func markQueueDone(ctx context.Context, rc redis.Conn, owner queues.OwnerID, cost int) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	return MsgQueue.Done(ctx, rc, owner, cost)
}

// PauseSending stops messages being popped for the given msg's channel until the given time
func PauseSending(ctx context.Context, rt *runtime.Runtime, msg *MsgOut, until time.Time) error {
	rc := rt.VK.Get()
	defer rc.Close()

	rt.Stats.RecordOutgoingBackoff(string(msg.Channel().ChannelType()))

	return MsgQueue.Pause(ctx, rc, msg.QueueOwner_, until)
}

// OnSendRequeued is called instead of OnSendComplete for a message the provider didn't take, putting it back in the
// queue to be sent before anything else queued for its channel
func OnSendRequeued(ctx context.Context, rt *runtime.Runtime, msg *MsgOut, clog *ChannelLog) error {
	rc := rt.VK.Get()
	defer rc.Close()

	batch := make([]byte, 0, len(msg.queued)+2)
	batch = append(append(append(batch, '['), msg.queued...), ']')

	if err := MsgQueue.Requeue(ctx, rc, msg.QueueOwner_, batch); err != nil {
		return err
	}

	rt.Stats.RecordOutgoingRequeue(string(msg.Channel().ChannelType()), clog.Elapsed)
	return nil
}

// OnSendComplete is called when the sender has finished trying to send a message, with what the send cost of the
// channel's throughput and any other URNs the provider reported for the recipient
func OnSendComplete(
	ctx context.Context, rt *runtime.Runtime, msg *MsgOut, status *StatusUpdate, cost int, otherURNs []urns.URN,
	clog *ChannelLog,
) {
	log := slog.With("channel", msg.Channel().UUID(), "msg", msg.UUID(), "clog", clog.UUID, "status", status)

	rc := rt.VK.Get()
	defer rc.Close()

	if err := markQueueDone(ctx, rc, msg.QueueOwner_, cost); err != nil {
		log.Error("unable to mark queue task complete", "error", err)
	}

	// if message won't be retried, mark as sent to avoid dupe sends
	if status.Status() != MsgStatusErrored {
		if err := sentMsgs.Add(ctx, rc, string(msg.UUID())); err != nil {
			log.Error("unable to mark message sent", "error", err)
		}
	}

	// if message was successfully sent, and we have a session timeout, update it
	wasSuccess := status.Status() == MsgStatusWired || status.Status() == MsgStatusSent || status.Status() == MsgStatusDelivered || status.Status() == MsgStatusRead
	if wasSuccess && msg.Session_ != nil && msg.Session_.Timeout > 0 {
		if err := insertTimeoutFire(ctx, rt, msg); err != nil {
			log.Error("unable to update session timeout", "error", err, "session_uuid", msg.Session_.UUID)
		}
	}

	// if the provider reported URNs for the recipient which we don't know them by, ask mailroom to append them
	if wasSuccess {
		unknown := make([]urns.URN, 0, len(otherURNs))
		for _, u := range otherURNs {
			if !msg.Contact().HasOtherURN(u) && u.Identity() != msg.URN().Identity() {
				unknown = append(unknown, u)
			}
		}
		if len(unknown) > 0 {
			if err := queueSentContactNewURNs(ctx, rt, rc, msg.Channel(), msg.Contact(), unknown); err != nil {
				log.Error("unable to queue contact_changed task", "error", err)
			}
		}
	}

	rt.Stats.RecordOutgoing(string(msg.Channel().ChannelType()), wasSuccess, clog.Elapsed)
}

// queues a contact_changed task to append the given URNs of the contact a message was sent to, where mailroom will
// accept them (see appendableURNs)
func queueSentContactNewURNs(ctx context.Context, rt *runtime.Runtime, rc redis.Conn, ch *Channel, ref *ContactReference, otherURNs []urns.URN) error {
	contact := &Contact{OrgID_: ch.OrgID_, ID_: ref.ID, UUID_: ref.UUID}

	toAppend, err := appendableContactURNs(ctx, rt, contact, otherURNs)
	if err != nil {
		return err
	}
	return queueContactNewURNs(ctx, rc, ch.OrgID_, contact.ID_, ch.ID_, toAppend)
}

const sqlInsertTimeoutFire = `
INSERT INTO contacts_contactfire(org_id, contact_id, fire_type, scope, fire_on, session_uuid, sprint_uuid)
                          VALUES($1, $2, 'T', '', $3, $4, $5)
ON CONFLICT DO NOTHING`

// insertTimeoutFire inserts a timeout fire for the session associated with the given msg
func insertTimeoutFire(ctx context.Context, rt *runtime.Runtime, m *MsgOut) error {
	timeoutOn := dates.Now().Add(time.Duration(m.Session_.Timeout) * time.Second)

	_, err := rt.DB.ExecContext(ctx, sqlInsertTimeoutFire, m.OrgID_, m.Contact_.ID, timeoutOn, m.Session_.UUID, m.Session_.SprintUUID)
	if err != nil {
		return fmt.Errorf("error inserting session timeout contact fire for session %s: %w", m.Session_.UUID, err)
	}
	return nil
}

// QuickRepliesToRows takes a slice of quick replies and re-organizes it into rows and columns
func QuickRepliesToRows(replies []QuickReply, maxRows, maxRowRunes, paddingRunes int) [][]QuickReply {
	// calculate rune length if it's all one row
	totalRunes := 0
	for i := range replies {
		totalRunes += utf8.RuneCountInString(replies[i].GetText()) + paddingRunes*2
	}

	if totalRunes <= maxRowRunes {
		// if all strings fit on a single row, do that
		return [][]QuickReply{replies}
	} else if len(replies) <= maxRows {
		// if each string can be a row, do that
		rows := make([][]QuickReply, len(replies))
		for i := range replies {
			rows[i] = []QuickReply{replies[i]}
		}
		return rows
	}

	rows := [][]QuickReply{{}}
	curRow := 0
	rowRunes := 0

	for _, reply := range replies {
		strRunes := utf8.RuneCountInString(reply.GetText()) + paddingRunes*2

		// take a new row if we can't fit this string and the current row isn't empty and we haven't hit the row limit
		if rowRunes+strRunes > maxRowRunes && len(rows[curRow]) > 0 && len(rows) < maxRows {
			rows = append(rows, []QuickReply{})
			curRow += 1
			rowRunes = 0
		}

		rows[curRow] = append(rows[curRow], reply)
		rowRunes += strRunes
	}
	return rows
}
