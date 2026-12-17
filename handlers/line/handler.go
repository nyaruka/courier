// API docs: https://developers.line.biz/en/reference/messaging-api/
package line

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"errors"

	"github.com/nyaruka/courier/v26/core/channels"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/handlers"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/gocommon/jsonx"
	"github.com/nyaruka/gocommon/urns"
	"github.com/nyaruka/goflow/core/events"
)

const (
	replySendURL = "https://api.line.me/v2/bot/message/reply"
	pushSendURL  = "https://api.line.me/v2/bot/message/push"
	loadingURL   = "https://api.line.me/v2/bot/chat/loading/start"
	mediaDataURL = "https://api-data.line.me/v2/bot/message"
	maxMsgSend   = 5

	signatureHeader = "X-Line-Signature"
)

var maxMsgLength = 2000

// see https://developers.line.biz/en/reference/messaging-api/#message-objects
var mediaSupport = map[handlers.MediaType]handlers.MediaTypeSupport{
	handlers.MediaTypeImage:       {Types: []string{"image/jpeg", "image/png"}, MaxBytes: 10 * 1024 * 1024},
	handlers.MediaTypeAudio:       {Types: []string{"audio/mp4"}, MaxBytes: 200 * 1024 * 1024},
	handlers.MediaTypeVideo:       {Types: []string{"video/mp4"}, MaxBytes: 200 * 1024 * 1024},
	handlers.MediaTypeApplication: {},
}

func init() {
	channels.RegisterHandler(newHandler)
}

type handler struct {
	handlers.BaseHandler
}

func newHandler(rt *runtime.Runtime, r *channels.Routes) channels.Handler {
	h := &handler{handlers.NewBaseHandler(rt, models.ChannelType("LN"), "Line")}

	r.AddReceive(h, http.MethodPost, "receive", channels.ReceiveKindMsg, handlers.JSONPayload(h.receiveMessage))
	return h
}

//	{
//		"events": [
//		  {
//			"replyToken": "nHuyWiB7yP5Zw52FIkcQobQuGDXCTA",
//			"type": "message",
//			"timestamp": 1462629479859,
//			"source": {
//			  "type": "user",
//			  "userId": "U4af4980629..."
//			},
//			"message": {
//			  "id": "325708",
//			  "type": "text",
//			  "text": "Hello, world"
//			}
//		  },
//		  {
//			"replyToken": "nHuyWiB7yP5Zw52FIkcQobQuGDXCTA",
//			"type": "follow",
//			"timestamp": 1462629479859,
//			"source": {
//			  "type": "user",
//			  "userId": "U4af4980629..."
//			}
//		  }
//		]
//	}
type moPayload struct {
	Events []struct {
		ReplyToken string `json:"replyToken"`
		Type       string `json:"type"`
		Timestamp  int64  `json:"timestamp"`
		Source     struct {
			Type   string `json:"type"`
			UserID string `json:"userId"`
		} `json:"source"`
		Message struct {
			ID              string  `json:"id"`
			Type            string  `json:"type"`
			Text            string  `json:"text"`
			Title           string  `json:"title"`
			Address         string  `json:"address"`
			Latitude        float64 `json:"latitude"`
			Longitude       float64 `json:"longitude"`
			ContentProvider struct {
				Type               string `json:"type"`
				OriginalContentURL string `json:"originalContentUrl"`
			} `json:"contentProvider"`
		} `json:"message"`
	} `json:"events"`
}

// receiveMessage is our receive function for incoming messages
func (h *handler) receiveMessage(ctx context.Context, channel *models.Channel, r *http.Request, payload *moPayload, in *channels.Received, clog *models.ChannelLog) error {
	if err := h.validateSignature(channel, r); err != nil {
		return channels.Unauthenticated(err)
	}

	for _, lineEvent := range payload.Events {
		if lineEvent.ReplyToken == "" || (lineEvent.Source.Type == "" && lineEvent.Source.UserID == "") || (lineEvent.Message.Type == "" && lineEvent.Message.ID == "") {
			continue
		}

		text := ""
		mediaURL := ""

		lineEventMsgType := lineEvent.Message.Type

		if lineEventMsgType == "text" {
			text = lineEvent.Message.Text

		} else if lineEventMsgType == "audio" || lineEventMsgType == "video" || lineEventMsgType == "image" || lineEventMsgType == "file" {
			if lineEvent.Message.ContentProvider.Type == "line" || lineEventMsgType == "file" {
				mediaURL = buildMediaURL(lineEvent.Message.ID)
			} else if lineEvent.Message.ContentProvider.Type == "external" {
				mediaURL = lineEvent.Message.ContentProvider.OriginalContentURL
			}

		} else if lineEventMsgType == "location" {
			mediaURL = fmt.Sprintf("geo:%f,%f", lineEvent.Message.Latitude, lineEvent.Message.Longitude)
			text = lineEvent.Message.Title
		} else {
			continue
		}

		// create our date from the timestamp (they give us millis, arg is nanos)
		date := time.Unix(0, lineEvent.Timestamp*1000000).UTC()

		urn, err := urns.New(urns.Line, lineEvent.Source.UserID)
		if err != nil {
			return errors.New("invalid line id")
		}

		msg := models.NewIncomingMsg(channel, urn, text, lineEvent.ReplyToken, clog).WithReceivedOn(date)

		if mediaURL != "" {
			msg.WithAttachment(mediaURL)
		}

		in.Msg(msg)
	}

	return nil

}

func buildMediaURL(mediaID string) string {
	mediaURL, _ := url.Parse(fmt.Sprintf("%s/%s/content", mediaDataURL, mediaID))
	return mediaURL.String()
}

// BuildAttachmentRequest to download media for message attachment with Bearer token set
func (h *handler) BuildAttachmentRequest(ctx context.Context, channel *models.Channel, attachmentURL string, clog *models.ChannelLog) (*http.Request, error) {
	token := channel.StringConfigForKey(models.ConfigAuthToken, "")
	if token == "" {
		return nil, fmt.Errorf("missing token for LN channel")
	}

	// set the access token as the authorization header
	req, _ := http.NewRequest(http.MethodGet, attachmentURL, nil)
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
	return req, nil
}

var _ channels.AttachmentRequestBuilder = (*handler)(nil)

func (h *handler) validateSignature(channel *models.Channel, r *http.Request) error {
	actual := r.Header.Get(signatureHeader)
	if actual == "" {
		return fmt.Errorf("missing request signature")
	}

	confSecret := channel.ConfigForKey(models.ConfigSecret, "")
	secret, isStr := confSecret.(string)
	if !isStr || secret == "" {
		return fmt.Errorf("invalid or missing auth token in config")
	}

	expected, err := calculateSignature(secret, r)
	if err != nil {
		return err
	}

	// compare signatures in way that isn't sensitive to a timing attack
	if !hmac.Equal(expected, []byte(actual)) {
		return fmt.Errorf("invalid request signature")
	}

	return nil
}

// see https://developers.line.biz/en/reference/messaging-api/#signature-validation
func calculateSignature(secret string, r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	body, err := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}

	// hash with SHA256
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	hash := mac.Sum(nil)

	// encode with Base64
	encoded := make([]byte, base64.StdEncoding.EncodedLen(len(hash)))
	base64.StdEncoding.Encode(encoded, hash)
	return encoded, nil
}

type mtTextMsg struct {
	Type       string        `json:"type"`
	Text       string        `json:"text"`
	QuickReply *mtQuickReply `json:"quickReply,omitempty"`
}

type mtQuickReply struct {
	Items []QuickReplyItem `json:"items"`
}

type QuickReplyItem struct {
	Type   string `json:"type"`
	Action struct {
		Type  string `json:"type"`
		Label string `json:"label"`
		Text  string `json:"text,omitempty"`
		URI   string `json:"uri,omitempty"`
	} `json:"action"`
}

type mtImageMsg struct {
	Type       string `json:"type"`
	URL        string `json:"originalContentUrl"`
	PreviewURL string `json:"previewImageUrl"`
}

type mtVideoMsg struct {
	Type       string `json:"type"`
	URL        string `json:"originalContentUrl"`
	PreviewURL string `json:"previewImageUrl"`
}

type mtAudioMsg struct {
	Type     string `json:"type"`
	URL      string `json:"originalContentUrl"`
	Duration int    `json:"duration"`
}

type mtPayload struct {
	To         string          `json:"to,omitempty"`
	ReplyToken string          `json:"replyToken,omitempty"`
	Messages   json.RawMessage `json:"messages"`
}

type mtResponse struct {
	Message string `json:"message"`
}

// LINE displays its loading indicator for the requested number of seconds or until a reply is sent,
// and only supports it in 1:1 chats
var sendableEvents = map[string]time.Duration{events.TypeTypingStarted: 15 * time.Second}

// SendableEvents declares support for typing indicators
func (h *handler) SendableEvents(*models.Channel) map[string]time.Duration {
	return sendableEvents
}

// SendEvent sends a typing started event to the contact as a loading indicator, see
// https://developers.line.biz/en/docs/messaging-api/use-loading-indicator/
func (h *handler) SendEvent(ctx context.Context, ch *models.Channel, event events.Event, clog *models.ChannelLog) error {
	typing, ok := event.(*events.TypingStarted)
	if !ok {
		return fmt.Errorf("unsupported event type: %s", event.Type())
	}

	authToken := ch.StringConfigForKey(models.ConfigAuthToken, "")
	if authToken == "" {
		return channels.ErrChannelConfig
	}

	payload := &struct {
		ChatID         string `json:"chatId"`
		LoadingSeconds int    `json:"loadingSeconds"`
	}{ChatID: typing.URN.Path(), LoadingSeconds: 20}

	req, err := http.NewRequest(http.MethodPost, loadingURL, bytes.NewReader(jsonx.MustMarshal(payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", authToken))

	resp, _, err := h.RequestHTTP(req, clog)
	if err := handlers.ErrorFromResponse(resp, err); err != nil {
		return err
	}

	return nil
}

func (h *handler) Send(ctx context.Context, msg *models.MsgOut, res *channels.SendResult, clog *models.ChannelLog) error {
	authToken := msg.Channel().StringConfigForKey(models.ConfigAuthToken, "")
	if authToken == "" {
		return channels.ErrChannelConfig
	}

	// all msg parts in JSON
	var jsonMsgs []string
	parts := handlers.SplitMsgByChannel(msg.Channel(), msg.Text(), maxMsgLength)
	qrs := handlers.FilterSupportedQuickReplies(msg.QuickReplies(), clog, models.QuickReplyTypeText, models.QuickReplyTypeLocation, models.QuickReplyTypeURL)

	attachments, err := handlers.ResolveAttachments(ctx, h.Runtime(), msg.Attachments(), mediaSupport, false, clog)
	if err != nil {
		return fmt.Errorf("error resolving attachments: %w", err)
	}

	// fill all msg parts with attachment parts
	for _, attachment := range attachments {

		var jsonMsg []byte
		var err error

		switch attachment.Type {
		case handlers.MediaTypeImage:
			jsonMsg, err = json.Marshal(mtImageMsg{Type: "image", URL: attachment.Media.URL(), PreviewURL: attachment.Media.URL()})
		case handlers.MediaTypeVideo:
			// LINE requires a preview image, so without a thumbnail the video can only be sent as a link
			if attachment.Thumbnail != nil {
				jsonMsg, err = json.Marshal(mtVideoMsg{Type: "video", URL: attachment.Media.URL(), PreviewURL: attachment.Thumbnail.URL()})
			} else {
				jsonMsg, err = json.Marshal(mtTextMsg{Type: "text", Text: attachment.URL})
			}
		case handlers.MediaTypeAudio:
			jsonMsg, err = json.Marshal(mtAudioMsg{Type: "audio", URL: attachment.Media.URL(), Duration: attachment.Media.Duration()})
		default:
			jsonMsg, err = json.Marshal(mtTextMsg{Type: "text", Text: attachment.URL})
		}

		if err == nil {
			jsonMsgs = append(jsonMsgs, string(jsonMsg))
		} else {
			return err
		}
	}

	// fill all msg parts with text parts
	for i, part := range parts {
		if i < (len(parts) - 1) {
			if jsonMsg, err := json.Marshal(mtTextMsg{Type: "text", Text: part}); err == nil {
				jsonMsgs = append(jsonMsgs, string(jsonMsg))
			}
		} else {
			mtTextMsg := mtTextMsg{Type: "text", Text: part}
			items := make([]QuickReplyItem, 0, len(qrs))
			for _, qr := range qrs {
				item := QuickReplyItem{Type: "action"}
				switch qr.Type {
				case models.QuickReplyTypeLocation:
					item.Action.Type = "location"
					item.Action.Label = qr.GetText()
					items = append(items, item)
				case models.QuickReplyTypeText:
					item.Action.Type = "message"
					item.Action.Label = qr.GetText()
					item.Action.Text = qr.GetText()
					items = append(items, item)
				case models.QuickReplyTypeURL:
					item.Action.Type = "uri"
					item.Action.Label = qr.GetText()
					item.Action.URI = qr.Extra
					items = append(items, item)
				}

			}
			if len(items) > 0 {
				mtTextMsg.QuickReply = &mtQuickReply{Items: items}
			}
			if jsonMsg, err := json.Marshal(mtTextMsg); err == nil {
				jsonMsgs = append(jsonMsgs, string(jsonMsg))
			}
		}
	}

	// send msg parts in batches
	var batch []string
	batchCount := 0

	for i, jsonMsg := range jsonMsgs {
		batch = append(batch, jsonMsg)
		batchCount++

		if batchCount == maxMsgSend || (i == len(jsonMsgs)-1) {
			req, err := buildSendMsgRequest(authToken, msg.URN().Path(), msg.ResponseToExternalID(), batch)
			if err != nil {
				return err
			}

			resp, respBody, err := h.RequestHTTP(req, clog)
			res.AddCost(1)

			if err == nil && resp.StatusCode/100 == 2 {
				batch = []string{}
				batchCount = 0
				continue
			}

			if err != nil || resp.StatusCode/100 == 5 {
				return channels.ErrConnectionFailed
			}
			// LINE rate limits per endpoint per channel with a 429, so retry rather than failing
			if handlers.IsThrottled(resp) {
				return channels.ErrConnectionThrottled
			}

			respPayload := &mtResponse{}
			err = json.Unmarshal(respBody, respPayload)
			if err != nil {
				return channels.ErrResponseUnparseable
			}

			errMsg := respPayload.Message
			if errMsg == "Invalid reply token" {
				req, err = buildSendMsgRequest(authToken, msg.URN().Path(), "", batch)
				if err != nil {
					return err
				}

				resp, respBody, err := h.RequestHTTP(req, clog)
				res.AddCost(1)

				if err != nil || resp.StatusCode/100 == 5 {
					return channels.ErrConnectionFailed
				}
				if handlers.IsThrottled(resp) {
					return channels.ErrConnectionThrottled
				}

				if resp.StatusCode/100 != 2 {
					respPayload := &mtResponse{}
					if err := json.Unmarshal(respBody, respPayload); err != nil {
						return channels.ErrResponseUnparseable
					}
					return channels.ErrFailedWithReason(strconv.Itoa(resp.StatusCode), respPayload.Message)
				}

				batch = []string{}
				batchCount = 0
			} else {
				return channels.ErrFailedWithReason(strconv.Itoa(resp.StatusCode), respPayload.Message)
			}
		}
	}

	return nil
}

func buildSendMsgRequest(authToken, to string, replyToken string, jsonMsgs []string) (*http.Request, error) {
	// convert from string slice to bytes JSON
	rawJsonMsgs := bytes.Buffer{}
	rawJsonMsgs.WriteString("[")

	for i, msgJson := range jsonMsgs {
		rawJsonMsgs.WriteString(msgJson)

		if i < len(jsonMsgs)-1 {
			rawJsonMsgs.WriteString(",")
		}
	}
	rawJsonMsgs.WriteString("]")
	payload := mtPayload{Messages: rawJsonMsgs.Bytes()}
	sendURL := ""

	// check if this sending is a response to user
	if replyToken != "" {
		sendURL = replySendURL
		payload.ReplyToken = replyToken
	} else {
		sendURL = pushSendURL
		payload.To = to
	}
	body := &bytes.Buffer{}

	if err := json.NewEncoder(body).Encode(payload); err != nil {
		return nil, err
	}
	// build our request
	req, err := http.NewRequest(http.MethodPost, sendURL, body)

	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", authToken))

	return req, nil
}
