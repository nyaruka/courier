// API docs: https://developers.viber.com/docs/api/rest-bot-api/
package viber

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/buger/jsonparser"
	"github.com/nyaruka/courier/v26/core/channels"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/handlers"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/gocommon/jsonx"
	"github.com/nyaruka/gocommon/urns"
)

const (
	configViberWelcomeMessage = "welcome_message"
	configButtonLayout        = "button_layout"

	viberSignatureHeader = "X-Viber-Content-Signature"
	sendURL              = "https://chatapi.viber.com/pa/send_message"
)

var (
	maxMsgLength         = 7000
	descriptionMaxLength = 512

	// https://developers.viber.com/docs/api/rest-bot-api/#error-codes
	sendErrorCodes = map[int]string{
		1:  "The webhook URL is not valid",
		2:  "The authentication token is not valid",
		3:  "There is an error in the request itself (missing comma, brackets, etc.)",
		4:  "Some mandatory data is missing",
		5:  "The receiver is not registered to Viber",
		6:  "The receiver is not subscribed to the account",
		7:  "The account is blocked",
		8:  "The account associated with the token is not a account.",
		9:  "The account is suspended",
		10: "No webhook was set for the account",
		11: "The receiver is using a device or a Viber version that don’t support accounts",
		12: "Rate control breach",
		13: "Maximum supported account version by all user’s devices is less than the minApiVersion in the message",
		14: "minApiVersion is not compatible to the message fields",
		15: "The account is not authorized",
		16: "Inline message not allowed",
		17: "The account is not inline",
		18: "Failed to post to public account. The bot is missing a Public Chat interface",
		19: "Cannot send broadcast message",
		20: "Attempt to send broadcast message from the bot",
		21: "The message sent is not supported in the destination country",
		22: "The bot does not support payment messages",
		23: "The non-billable bot has reached the monthly threshold of free out of session messages",
		24: "No balance for a billable bot (when the “free out of session messages” threshold has been reached)",
	}
)

func init() {
	channels.RegisterHandler(newHandler)
}

type handler struct {
	handlers.BaseHandler
}

// ReportsStatus declares that the provider reports on sent messages
func (h *handler) ReportsStatus(*models.Channel) bool {
	return true
}

func newHandler(rt *runtime.Runtime, r *channels.Routes) channels.Handler {
	h := &handler{handlers.NewBaseHandler(rt, models.ChannelType("VP"), "Viber")}

	r.AddReceive(h, http.MethodPost, "receive", channels.ReceiveKindAny, handlers.JSONPayload(h.receiveAny))
	return h
}

type eventPayload struct {
	Event        string `json:"event"         validate:"required"`
	Timestamp    int64  `json:"timestamp"     validate:"required"`
	MessageToken int64  `json:"message_token" validate:"required"`
	UserID       string `json:"user_id"`
	Sender       struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"sender"`
	User struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"user"`
	Message struct {
		Text      string `json:"text"`
		Media     string `json:"media"`
		StickerID string `json:"sticker_id"`
		Contact   struct {
			Name        string `json:"name"`
			PhoneNumber string `json:"phone_number"`
		}
		Location struct {
			Latitude  float64 `json:"lat"`
			Longitude float64 `json:"lon"`
		}
		Type         string `json:"type"`
		TrackingData string `json:"tracking_data"`
	} `json:"message"`
}

type welcomeMessagePayload struct {
	AuthToken    string            `json:"auth_token"`
	Text         string            `json:"text"`
	Type         string            `json:"type"`
	TrackingData string            `json:"tracking_data"`
	Sender       map[string]string `json:"sender,omitempty"`
}

// receiveAny is our receive function for the single URL Viber delivers messages, statuses, contact events and
// its verification handshake through
func (h *handler) receiveAny(ctx context.Context, channel *models.Channel, r *http.Request, payload *eventPayload, in *channels.Received, clog *models.ChannelLog) error {
	if err := h.validateSignature(channel, r); err != nil {
		return channels.Unauthenticated(err)
	}

	event := payload.Event
	switch event {
	case "webhook":
		in.As(channels.ReceiveKindVerify)

		return channels.Ignore("webhook valid")

	case "conversation_started":
		in.As(channels.ReceiveKindEvent)

		msgText := channel.StringConfigForKey(configViberWelcomeMessage, "")
		if msgText == "" {
			return channels.Ignore("ignored conversation start")
		}

		viberID := payload.User.ID
		ContactName := payload.User.Name

		// build the URN
		urn, err := urns.New(urns.Viber, viberID)
		if err != nil {
			return errors.New("invalid viber id")
		}
		// build the channel event
		channelEvent := models.NewChannelEvent(channel, models.EventTypeWelcomeMessage, urn, clog).WithContactName(ContactName)
		in.Event(channelEvent)

		// the response to this is itself the welcome message, so the standard responses can't say it
		return welcomeMessageReply(channel, channelEvent)

	case "subscribed":
		in.As(channels.ReceiveKindEvent)

		viberID := payload.User.ID
		ContactName := payload.User.Name

		// build the URN
		urn, err := urns.New(urns.Viber, viberID)
		if err != nil {
			return errors.New("invalid viber id")
		}

		in.Event(models.NewChannelEvent(channel, models.EventTypeNewConversation, urn, clog).WithContactName(ContactName))
		return nil

	case "unsubscribed":
		in.As(channels.ReceiveKindEvent)

		viberID := payload.UserID

		// build the URN
		urn, err := urns.New(urns.Viber, viberID)
		if err != nil {
			return errors.New("invalid viber id")
		}

		in.Event(models.NewChannelEvent(channel, models.EventTypeStopContact, urn, clog))
		return nil

	case "failed":
		in.As(channels.ReceiveKindStatus)

		in.Status(models.NewStatusUpdateByExternalID(channel, fmt.Sprintf("%d", payload.MessageToken), models.MsgStatusFailed, clog))
		return nil

	case "delivered":
		in.As(channels.ReceiveKindStatus)

		// we ignore delivered events for viber as they send these for incoming messages too and its not worth the db hit to verify that
		return channels.Ignore("ignoring delivered status")

	case "message":
		in.As(channels.ReceiveKindMsg)

		sender := payload.Sender.ID
		if sender == "" {
			return fmt.Errorf("missing required sender id")
		}

		contactName := payload.Sender.Name

		// create our URN
		urn, err := urns.New(urns.Viber, sender)
		if err != nil {
			return errors.New("invalid viber id")
		}

		text := payload.Message.Text
		mediaURL := ""

		// process any attached media
		messageType := payload.Message.Type
		switch messageType {

		case "picture":
			mediaURL = payload.Message.Media

		case "video":
			mediaURL = payload.Message.Media

		case "sticker":
			mediaURL = fmt.Sprintf("https://viber.github.io/docs/img/stickers/%s.png", payload.Message.StickerID)

		case "contact":
			text = fmt.Sprintf("%s: %s", payload.Message.Contact.Name, payload.Message.Contact.PhoneNumber)

		case "url":
			text = payload.Message.Media

		case "location":
			mediaURL = fmt.Sprintf("geo:%f,%f", payload.Message.Location.Latitude, payload.Message.Location.Longitude)

		case "text":
			text = payload.Message.Text

		default:
			return fmt.Errorf("unknown message type: %s", messageType)
		}

		if text == "" && mediaURL == "" {
			return fmt.Errorf("missing text or media in message in request body")
		}

		// build our msg
		msg := models.NewIncomingMsg(channel, urn, text, fmt.Sprintf("%d", payload.MessageToken), clog).WithContactName(contactName)
		if mediaURL != "" {
			msg.WithAttachment(mediaURL)
		}
		in.Msg(msg)
		return nil
	}

	return fmt.Errorf("not handled, unknown event: %s", event)
}

func welcomeMessageReply(channel *models.Channel, event channels.Event) error {
	authToken := channel.StringConfigForKey(models.ConfigAuthToken, "")
	msgText := channel.StringConfigForKey(configViberWelcomeMessage, "")
	payload := welcomeMessagePayload{
		AuthToken:    authToken,
		Text:         msgText,
		Type:         "text",
		TrackingData: string(event.EventUUID()),
	}

	return channels.Reply("application/json", jsonx.MustMarshal(payload))
}

// see https://developers.viber.com/docs/api/rest-bot-api/#callbacks
func (h *handler) validateSignature(channel *models.Channel, r *http.Request) error {
	actual := r.Header.Get(viberSignatureHeader)
	if actual == "" {
		return fmt.Errorf("missing request signature")
	}

	authToken := channel.StringConfigForKey(models.ConfigAuthToken, "")
	if authToken == "" {
		return fmt.Errorf("invalid or missing auth token in config")
	}

	// read our body
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}

	r.Body = io.NopCloser(bytes.NewBuffer(body))
	expected := calculateSignature(authToken, body)

	// compare signatures in way that isn't sensitive to a timing attack
	if !hmac.Equal([]byte(expected), []byte(actual)) {
		return fmt.Errorf("invalid request signature: %s", actual)
	}

	return nil
}

func calculateSignature(authToken string, contents []byte) string {
	mac := hmac.New(sha256.New, []byte(authToken))
	mac.Write(contents)
	return hex.EncodeToString(mac.Sum(nil))
}

type mtPayload struct {
	AuthToken    string            `json:"auth_token"`
	Receiver     string            `json:"receiver"`
	Text         string            `json:"text,omitempty"`
	Type         string            `json:"type"`
	TrackingData string            `json:"tracking_data"`
	Sender       map[string]string `json:"sender,omitempty"`
	Media        string            `json:"media,omitempty"`
	Size         int               `json:"size,omitempty"`
	FileName     string            `json:"file_name,omitempty"`
	Keyboard     *Keyboard         `json:"keyboard,omitempty"`
}

type mtResponse struct {
	Status        int    `json:"status"`
	StatusMessage string `json:"status_message"`
}

func (h *handler) Send(ctx context.Context, msg *models.MsgOut, res *channels.SendResult, clog *models.ChannelLog) error {
	authToken := msg.Channel().StringConfigForKey(models.ConfigAuthToken, "")
	if authToken == "" {
		return channels.ErrChannelConfig
	}

	// figure out whether we have a keyboard to send as well
	qrs := handlers.FilterSupportedQuickReplies(msg.QuickReplies(), clog, models.QuickReplyTypeText, models.QuickReplyTypeLocation, models.QuickReplyTypeURL)
	var keyboard *Keyboard

	if len(qrs) > 0 {
		buttonLayout := msg.Channel().ConfigForKey(configButtonLayout, map[string]any{}).(map[string]any)
		keyboard = NewKeyboardFromReplies(qrs, buttonLayout)
	}

	for _, part := range handlers.SplitMsg(msg, handlers.SplitOptions{MaxTextLen: maxMsgLength, MaxCaptionLen: descriptionMaxLength, Captionable: []handlers.MediaType{handlers.MediaTypeImage}}) {
		msgType := "text"
		attSize := -1
		attURL := ""
		filename := ""
		msgText := ""
		var err error

		if part.Type == handlers.MsgPartTypeAttachment || part.Type == handlers.MsgPartTypeCaptionedAttachment {
			mediaType, mediaURL := handlers.SplitAttachment(part.Attachment)
			switch strings.Split(mediaType, "/")[0] {
			case "image":
				msgType = "picture"
				attURL = mediaURL
				msgText = part.Text

			case "video":
				msgType = "video"
				attURL = mediaURL
				attSize, err = h.getAttachmentSize(mediaURL, clog)
				if err != nil {
					return err
				}
				msgText = ""

			case "audio":
				msgType = "file"
				attURL = mediaURL
				attSize, err = h.getAttachmentSize(mediaURL, clog)
				if err != nil {
					return err
				}
				filename = "Audio"
				msgText = ""

			default:
				// sent as a link, as a text message with no text is rejected and would fail the whole message
				clog.Error(models.ErrorMediaUnsupported(mediaType))
				msgText = mediaURL
			}

		} else {
			msgText = part.Text
		}

		payload := mtPayload{
			AuthToken:    authToken,
			Receiver:     msg.URN().Path(),
			Text:         msgText,
			Type:         msgType,
			TrackingData: string(msg.UUID()),
			Media:        attURL,
			FileName:     filename,
			Keyboard:     keyboard,
		}
		if attSize != -1 {
			payload.Size = attSize
		}

		requestBody := &bytes.Buffer{}
		err = json.NewEncoder(requestBody).Encode(payload)
		if err != nil {
			return err
		}

		// build our request
		req, err := http.NewRequest(http.MethodPost, sendURL, requestBody)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		resp, respBody, err := h.RequestHTTP(req, clog)
		res.AddCost(1)
		if err := handlers.ErrorFromResponse(resp, err); err != nil {
			return err
		}

		respPayload := &mtResponse{}
		err = json.Unmarshal(respBody, respPayload)
		if err != nil {
			return channels.ErrResponseUnparseable
		}

		if respPayload.Status != 0 {
			errorMessage, found := sendErrorCodes[respPayload.Status]
			if !found {
				errorMessage = "General error"
			}
			return channels.ErrFailedWithReason(strconv.Itoa(respPayload.Status), errorMessage)
		}

		// read on its own so that a token we can't parse never fails a send Viber has accepted, and formatted as
		// failed events report it
		if token, err := jsonparser.GetInt(respBody, "message_token"); err == nil && token != 0 {
			res.AddExternalID(fmt.Sprintf("%d", token))
		}

		keyboard = nil
	}
	return nil
}

func (h *handler) getAttachmentSize(u string, clog *models.ChannelLog) (int, error) {
	req, err := http.NewRequest(http.MethodHead, u, nil)
	if err != nil {
		return 0, err
	}

	resp, _, err := h.RequestHTTP(req, clog)
	if err != nil || resp.StatusCode/100 != 2 {
		return 0, errors.New("unable to get attachment size")
	}

	contentLenHdr := resp.Header.Get("Content-Length")

	if resp.Header.Get("Content-Length") != "" {
		contentLength, err := strconv.Atoi(contentLenHdr)
		if err == nil {
			return contentLength, nil
		}
	}

	return 0, nil
}
