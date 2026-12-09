package whatsapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nyaruka/courier/v26/core/channels"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/gocommon/urns"
)

// see https://developers.facebook.com/docs/whatsapp/cloud-api/webhooks/payload-examples#message-status-updates
var StatusMapping = map[string]models.MsgStatus{
	"sent":      models.MsgStatusSent,
	"delivered": models.MsgStatusDelivered,
	"read":      models.MsgStatusRead,
	"failed":    models.MsgStatusFailed,
}

var IgnoreStatuses = map[string]bool{
	"deleted": true,
}

var WACThrottlingErrorCodes = []int{4, 80007, 130429, 131048, 131056, 133016}

// WACRetryableErrorCodes are error codes for transient failures that should be retried rather than failed. 131053
// is a media upload/download error which is often caused by Meta failing to fetch the media from the given link.
var WACRetryableErrorCodes = []int{131053}

// see https://developers.facebook.com/docs/whatsapp/cloud-api/reference/media#example-2
type MOMedia struct {
	Caption  string `json:"caption"`
	Filename string `json:"filename"`
	ID       string `json:"id"`
	Mimetype string `json:"mime_type"`
	SHA256   string `json:"sha256"`
}

type WAError struct {
	Code  int    `json:"code"`
	Title string `json:"title"`
}

func (e WAError) ErrorChannelLog(clog *models.ChannelLog) {
	clog.Error(models.ErrorExternal(strconv.Itoa(e.Code), e.Title))
}

// note that we deliberately don't read the parent_user_id / from_parent_user_id fields that accompany the BSUID
// fields below - a parent BSUID identifies the user across a business's portfolios rather than to this channel, and
// isn't an address we can send to, so it isn't a messaging identity we have any use for
type WAContact struct {
	Profile struct {
		Name string `json:"name"`
	} `json:"profile"`
	WaID   string `json:"wa_id"`
	UserID string `json:"user_id"`
}

type WAMessage struct {
	ID         string `json:"id"`
	GroupID    string `json:"group_id,omitempty"`
	From       string `json:"from"`
	FromUserID string `json:"from_user_id"`
	Timestamp  string `json:"timestamp"`
	Type       string `json:"type"`
	Context    *struct {
		Forwarded           bool   `json:"forwarded"`
		FrequentlyForwarded bool   `json:"frequently_forwarded"`
		From                string `json:"from"`
		ID                  string `json:"id"`
	} `json:"context"`
	Text struct {
		Body string `json:"body"`
	} `json:"text"`
	Image    *MOMedia `json:"image"`
	Audio    *MOMedia `json:"audio"`
	Video    *MOMedia `json:"video"`
	Document *MOMedia `json:"document"`
	Voice    *MOMedia `json:"voice"`
	Location *struct {
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
		Name      string  `json:"name"`
		Address   string  `json:"address"`
	} `json:"location"`
	Button *struct {
		Text    string `json:"text"`
		Payload string `json:"payload"`
	} `json:"button"`
	Interactive struct {
		Type        string `json:"type"`
		ButtonReply struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"button_reply,omitempty"`
		ListReply struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"list_reply,omitempty"`
		NFMReply struct {
			Name         string `json:"name"`
			Body         string `json:"body"`
			ResponseJSON string `json:"response_json"`
		} `json:"nfm_reply,omitempty"`
	} `json:"interactive,omitempty"`
	Errors []WAError `json:"errors"`
}

// Identifier returns the identifier of the sender of this message. Normally that's their phone number, but a user
// who has adopted a WhatsApp username has their phone number omitted from the webhook entirely unless the business
// meets one of the phone number retention conditions, and is identified only by their business-scoped user ID.
// See https://developers.facebook.com/documentation/business-messaging/whatsapp/business-scoped-user-ids/
func (m WAMessage) Identifier() string {
	if m.From != "" {
		return m.From
	}
	return m.FromUserID
}

func (m WAMessage) ExtractData(clog *models.ChannelLog) (time.Time, urns.URN, string, string, string, error, error) {
	var err error
	var finalErr error
	var date time.Time
	var urn urns.URN
	var text string
	var mediaURL string
	var mediaID string

	// create our date from the timestamp
	ts, err := strconv.ParseInt(m.Timestamp, 10, 64)
	if err != nil {
		finalErr = fmt.Errorf("invalid timestamp: %s", m.Timestamp)
		return date, urn, text, mediaURL, mediaID, err, finalErr
	}
	date = parseTimestamp(ts)

	urn, err = urns.New(urns.WhatsApp, m.Identifier())
	if err != nil {
		finalErr = errors.New("invalid whatsapp id")
		return date, urn, text, mediaURL, mediaID, err, finalErr
	}

	for _, msgError := range m.Errors {
		msgError.ErrorChannelLog(clog)
	}

	text, mediaURL, mediaID, err = m.ExtractTextAndMedia()

	return date, urn, text, mediaURL, mediaID, err, finalErr
}

func parseTimestamp(ts int64) time.Time {
	// sometimes Facebook sends timestamps in milliseconds rather than seconds
	if ts >= 1_000_000_000_000 {
		slog.Error("meta webhook timestamp is in milliseconds instead of seconds", "timestamp", ts)
		return time.Unix(0, ts*1000000).UTC()
	}
	return time.Unix(ts, 0).UTC()
}

func (m WAMessage) ExtractTextAndMedia() (string, string, string, error) {
	text := ""
	mediaURL := ""
	mediaID := ""
	var err error

	if m.Type == "text" {
		text = m.Text.Body
	} else if m.Type == "audio" && m.Audio != nil {
		text = m.Audio.Caption
		mediaID = m.Audio.ID
	} else if m.Type == "voice" && m.Voice != nil {
		text = m.Voice.Caption
		mediaID = m.Voice.ID
	} else if m.Type == "button" && m.Button != nil {
		text = m.Button.Text
	} else if m.Type == "document" && m.Document != nil {
		text = m.Document.Caption
		mediaID = m.Document.ID
	} else if m.Type == "image" && m.Image != nil {
		text = m.Image.Caption
		mediaID = m.Image.ID
	} else if m.Type == "video" && m.Video != nil {
		text = m.Video.Caption
		mediaID = m.Video.ID
	} else if m.Type == "location" && m.Location != nil {
		mediaURL = fmt.Sprintf("geo:%f,%f", m.Location.Latitude, m.Location.Longitude)
	} else if m.Type == "interactive" && m.Interactive.Type == "button_reply" {
		text = m.Interactive.ButtonReply.Title
	} else if m.Type == "interactive" && m.Interactive.Type == "list_reply" {
		text = m.Interactive.ListReply.Title
	} else if m.Type == "interactive" && m.Interactive.Type == "nfm_reply" {
		text = m.Interactive.NFMReply.Body
	} else {
		// we received a message type we do not support.
		err = fmt.Errorf("unsupported message type %s", m.Type)
	}

	return text, mediaURL, mediaID, err

}

// ExtractPayload returns the structured payload of this message if it has one - i.e. for a flow (nfm) reply, the
// response JSON if it's a valid JSON object - or nil if it doesn't.
func (m WAMessage) ExtractPayload() json.RawMessage {
	if m.Type == "interactive" && m.Interactive.Type == "nfm_reply" {
		raw := strings.TrimSpace(m.Interactive.NFMReply.ResponseJSON)
		if strings.HasPrefix(raw, "{") && json.Valid([]byte(raw)) {
			return json.RawMessage(raw)
		}
	}
	return nil
}

type WAStatus struct {
	ID           string `json:"id"`
	RecipientID  string `json:"recipient_id"`
	Status       string `json:"status"`
	Timestamp    string `json:"timestamp"`
	Type         string `json:"type"`
	Conversation *struct {
		ID     string `json:"id"`
		Origin *struct {
			Type string `json:"type"`
		} `json:"origin"`
	} `json:"conversation"`
	Pricing *struct {
		PricingModel string `json:"pricing_model"`
		Billable     bool   `json:"billable"`
		Category     string `json:"category"`
	} `json:"pricing"`
	Errors []WAError `json:"errors"`
}

type WAMetadata struct {
	DisplayPhoneNumber string `json:"display_phone_number"`
	PhoneNumberID      string `json:"phone_number_id"`
}

type Change struct {
	Field string `json:"field"`
	Value struct {
		MessagingProduct string      `json:"messaging_product"`
		Metadata         *WAMetadata `json:"metadata"`
		Contacts         []WAContact `json:"contacts"`
		Messages         []WAMessage `json:"messages"`
		Statuses         []WAStatus  `json:"statuses"`
		Errors           []WAError   `json:"errors"`
	} `json:"value"`
}

// see https://developers.facebook.com/docs/whatsapp/cloud-api/guides/send-messages#media-messages
type Media struct {
	ID       string `json:"id,omitempty"`
	Link     string `json:"link,omitempty"`
	Caption  string `json:"caption,omitempty"`
	Filename string `json:"filename,omitempty"`
}

type Section struct {
	Title string       `json:"title,omitempty"`
	Rows  []SectionRow `json:"rows" validate:"required"`
}

type SectionRow struct {
	ID          string `json:"id" validate:"required"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

type Button struct {
	Type  string `json:"type" validate:"required"`
	Reply struct {
		ID    string `json:"id" validate:"required"`
		Title string `json:"title" validate:"required"`
	} `json:"reply" validate:"required"`
}

type Param struct {
	Type    string `json:"type"`
	Text    string `json:"text,omitempty"`
	Payload string `json:"payload,omitempty"`
	Image   *struct {
		Link string `json:"link,omitempty"`
	} `json:"image,omitempty"`
	Video *struct {
		Link string `json:"link,omitempty"`
	} `json:"video,omitempty"`
	Document *struct {
		Link     string `json:"link,omitempty"`
		Filename string `json:"filename,omitempty"`
	} `json:"document,omitempty"`
}

type Component struct {
	Type    string   `json:"type"`
	SubType string   `json:"sub_type,omitempty"`
	Index   string   `json:"index,omitempty"`
	Params  []*Param `json:"parameters"`
}

type Text struct {
	Body       string `json:"body"`
	PreviewURL *bool  `json:"preview_url,omitempty"` // omitted for Direct Send messages which don't support it
}

type Language struct {
	Policy string `json:"policy"`
	Code   string `json:"code"`
}

// see https://developers.facebook.com/docs/whatsapp/cloud-api/reference/messages#template-object
// e.g. https://developers.facebook.com/docs/whatsapp/cloud-api/reference/messages#template-messages
type Template struct {
	Name       string       `json:"name"`
	Language   *Language    `json:"language"`
	Components []*Component `json:"components,omitempty"`
}

// payload of a navigate flow action, specifying the entry screen and optionally its initial data
type FlowActionPayload struct {
	Screen string            `json:"screen"`
	Data   map[string]string `json:"data,omitempty"`
}

// parameters for flow actions (https://developers.facebook.com/docs/whatsapp/flows/gettingstarted/sendingaflow)
// and cta_url actions (https://developers.facebook.com/docs/whatsapp/cloud-api/messages/interactive-cta-url-messages)
type ActionParameters struct {
	FlowMessageVersion string             `json:"flow_message_version,omitempty"`
	FlowID             string             `json:"flow_id,omitempty"`
	FlowCTA            string             `json:"flow_cta,omitempty"`
	FlowAction         string             `json:"flow_action,omitempty"`
	FlowActionPayload  *FlowActionPayload `json:"flow_action_payload,omitempty"`
	FlowToken          string             `json:"flow_token,omitempty"`
	DisplayText        string             `json:"display_text,omitempty"`
	URL                string             `json:"url,omitempty"`
}

type Header struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Video    *Media `json:"video,omitempty"`
	Image    *Media `json:"image,omitempty"`
	Document *Media `json:"document,omitempty"`
}

type Action struct {
	Name       string            `json:"name,omitempty"`
	Button     string            `json:"button,omitempty"`
	Sections   []Section         `json:"sections,omitempty"`
	Buttons    []Button          `json:"buttons,omitempty"`
	Parameters *ActionParameters `json:"parameters,omitempty"`
}

// see https://developers.facebook.com/docs/whatsapp/cloud-api/reference/messages#interactive-object
// e.g. https://developers.facebook.com/docs/whatsapp/cloud-api/reference/messages#interactive-messages
type Interactive struct {
	Type   string  `json:"type"`
	Header *Header `json:"header,omitempty"`
	Body   struct {
		Text string `json:"text"`
	} `json:"body" validate:"required"`
	Footer *struct {
		Text string `json:"text"`
	} `json:"footer,omitempty"`
	Action *Action `json:"action,omitempty"`
}

// see https://developers.facebook.com/docs/whatsapp/cloud-api/guides/send-messages#request-syntax
// e.g. https://developers.facebook.com/docs/whatsapp/cloud-api/reference/messages#message-object
type SendRequest struct {
	MessagingProduct string `json:"messaging_product"`
	RecipientType    string `json:"recipient_type"`
	To               string `json:"to,omitempty"`
	Recipient        string `json:"recipient,omitempty"`
	Type             string `json:"type"`

	// utility or authentication to send the message with Direct Send, omitted for a regular service message
	Category string `json:"category,omitempty"`

	Text *Text `json:"text,omitempty"`

	Document *Media `json:"document,omitempty"`
	Image    *Media `json:"image,omitempty"`
	Audio    *Media `json:"audio,omitempty"`
	Video    *Media `json:"video,omitempty"`

	Interactive *Interactive `json:"interactive,omitempty"`

	Template *Template `json:"template,omitempty"`
}

// see https://developers.facebook.com/docs/whatsapp/cloud-api/guides/send-messages#response-syntax
// e.g. https://developers.facebook.com/docs/whatsapp/cloud-api/reference/messages#successful-response
type SendResponse struct {
	Contacts []*struct {
		WaID   string `json:"wa_id"`
		UserID string `json:"user_id"`
	} `json:"contacts"`
	Messages []*struct {
		ID string `json:"id"`
	} `json:"messages"`
	Error struct {
		Message string `json:"message"`
		Code    int    `json:"code"`
		Data    struct {
			Details string `json:"details"`
		} `json:"error_data"`
	} `json:"error"`
}

// A request to mark an incoming message as read and show a typing indicator, which lasts until a reply
// is sent or 25 seconds pass. See https://developers.facebook.com/docs/whatsapp/cloud-api/typing-indicators
type TypingRequest struct {
	MessagingProduct string `json:"messaging_product"`
	Status           string `json:"status"`
	MessageID        string `json:"message_id"`
	TypingIndicator  struct {
		Type string `json:"type"`
	} `json:"typing_indicator"`
}

// NewTypingRequest creates a typing indicator request referencing the given incoming message
func NewTypingRequest(msgID string) *TypingRequest {
	r := &TypingRequest{MessagingProduct: "whatsapp", Status: "read", MessageID: msgID}
	r.TypingIndicator.Type = "text"
	return r
}

// UserID returns the user_id from the first contact in the response if present.
func (r *SendResponse) UserID() string {
	if len(r.Contacts) > 0 && r.Contacts[0] != nil {
		return r.Contacts[0].UserID
	}
	return ""
}

// ExternalID returns the ID of the first message in the response if present.
func (r *SendResponse) ExternalID() string {
	if len(r.Messages) > 0 && r.Messages[0] != nil {
		return r.Messages[0].ID
	}
	return ""
}

// Err returns the appropriate send error if this response contains an error, or nil if it doesn't.
func (r *SendResponse) Err() error {
	if r.Error.Code != 0 || r.Error.Message != "" {
		// generic errors like (#100) Invalid parameter have the useful part in the details
		message := r.Error.Message
		if r.Error.Data.Details != "" {
			message = fmt.Sprintf("%s: %s", message, r.Error.Data.Details)
		}
		return SendErrorFromCode(r.Error.Code, message)
	}
	return nil
}

// ParseSendResponse parses the given response body from a send request, returning the parsed response and the
// appropriate send error if it indicates the message couldn't be sent.
func ParseSendResponse(statusCode int, respBody []byte) (*SendResponse, error) {
	respPayload := &SendResponse{}
	parseErr := json.Unmarshal(respBody, respPayload)

	if parseErr == nil {
		if err := respPayload.Err(); err != nil {
			return nil, err
		}
	}
	// a rejection without an error we understand, e.g. a gateway refusing the credentials, is just a failed send
	if statusCode/100 != 2 {
		return nil, channels.ErrResponseStatus
	}
	if parseErr != nil {
		return nil, channels.ErrResponseUnparseable
	}
	return respPayload, nil
}

// SendErrorFromCode maps an error code and message in a send response to the appropriate send error.
func SendErrorFromCode(code int, message string) error {
	if code == 429 || slices.Contains(WACThrottlingErrorCodes, code) {
		return channels.ErrConnectionThrottled
	}
	if slices.Contains(WACRetryableErrorCodes, code) {
		return channels.ErrRetryableWithReason(strconv.Itoa(code), message)
	}
	return channels.ErrFailedWithReason(strconv.Itoa(code), message)
}
