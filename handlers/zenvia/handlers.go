// API docs: https://zenvia.github.io/zenvia-openapi-spec/v2/
package zenvia

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/nyaruka/courier/v26/core/channels"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/handlers"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/gocommon/gsm7"
	"github.com/nyaruka/gocommon/jsonx"
	"github.com/nyaruka/gocommon/urns"
)

const (
	whatsappSendURL = "https://api.zenvia.com/v2/channels/whatsapp/messages"
	smsSendURL      = "https://api.zenvia.com/v2/channels/sms/messages"
)

var maxMsgLength = 1152

func init() {
	channels.RegisterHandler(newHandler("ZVW", "Zenvia WhatsApp"))
	channels.RegisterHandler(newHandler("ZVS", "Zenvia SMS"))
}

type handler struct {
	handlers.BaseHandler
}

// ReportsStatus declares that the provider reports on sent messages
func (h *handler) ReportsStatus(*models.Channel) bool {
	return true
}

func newHandler(channelType models.ChannelType, name string) channels.NewHandlerFunc {
	return func(rt *runtime.Runtime, r *channels.Routes) channels.Handler {
		h := &handler{handlers.NewBaseHandler(rt, channelType, name)}
		r.AddReceive(h, http.MethodPost, "receive", channels.ReceiveKindMsg, handlers.JSONPayload(h.receiveMessage))
		r.AddReceive(h, http.MethodPost, "status", channels.ReceiveKindStatus, handlers.JSONPayload(h.receiveStatus))
		return h
	}
}

type moContent struct {
	Type         string  `json:"type"   validate:"required"`
	Text         string  `json:"text"`
	Payload      string  `json:"payload"`
	FileURL      string  `json:"fileUrl"`
	FileMimeType string  `json:"fileMimeType"`
	FileCaption  string  `json:"fileCaption"`
	FileName     string  `json:"fileName"`
	Longitude    float32 `json:"longitude"`
	Latitude     float32 `json:"latitude"`
	Name         string  `json:"name"`
	Address      string  `json:"address"`
	URL          string  `json:"url"`
}

type moPayload struct {
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"     validate:"required"`
	Type      string `json:"type"          validate:"required" `
	Message   struct {
		ID        string      `json:"id"          validate:"required"`
		From      string      `json:"from"        validate:"required"`
		To        string      `json:"to"          validate:"required" `
		Direction string      `json:"direction"   validate:"required" `
		Channel   string      `json:"channel"`
		Contents  []moContent `json:"contents"    validate:"required" `
	} `json:"message"`
	Visitor struct {
		Name string `json:"name"`
	}
}

// receiveMessage is our receive function for incoming messages
func (h *handler) receiveMessage(ctx context.Context, channel *models.Channel, r *http.Request, payload *moPayload, in *channels.Received, clog *models.ChannelLog) error {
	if strings.ToUpper(payload.Type) != "MESSAGE" {
		return fmt.Errorf("unsupported event type: %s", payload.Type)
	}

	// create our date from the timestamp
	// 2017-05-03T06:04:45Z
	date, err := time.Parse("2006-01-02T15:04:05Z", payload.Timestamp)
	if err != nil {
		return fmt.Errorf("invalid date format: %s", payload.Timestamp)
	}

	if strings.ToUpper(payload.Message.Direction) != "IN" {
		return channels.Ignore("ignoring request, not incoming messages")
	}

	// create our URN
	urn, err := urns.New(urns.WhatsApp, payload.Message.From)
	if err != nil {
		return errors.New("invalid whatsapp id")
	}

	contactName := payload.Visitor.Name

	// the contents of a payload are the parts of a single message and so share its id - we combine them into one
	// msg with attachments rather than creating a msg per part, which would see all but the first part discarded
	// as duplicates of the first
	texts := make([]string, 0, len(payload.Message.Contents))
	attachments := make([]string, 0, len(payload.Message.Contents))

	for _, content := range payload.Message.Contents {
		switch content.Type {
		case "text":
			if content.Text != "" {
				texts = append(texts, content.Text)
			}
		case "location":
			attachments = append(attachments, fmt.Sprintf("geo:%f,%f", content.Latitude, content.Longitude))
		case "file":
			if content.FileURL != "" {
				attachments = append(attachments, content.FileURL)
			}
		default:
			// we received a message type we do not support.
			channels.LogRequestError(r, channel, fmt.Errorf("unsupported message type %s", content.Type))
		}
	}

	// build our msg
	msg := models.NewIncomingMsg(channel, urn, strings.Join(texts, "\n"), payload.Message.ID, clog).WithReceivedOn(date.UTC()).WithContactName(contactName)
	for _, attachment := range attachments {
		msg.WithAttachment(attachment)
	}

	in.Msg(msg)
	return nil
}

var statusMapping = map[string]models.MsgStatus{
	"REJECTED":      models.MsgStatusFailed,
	"NOT_DELIVERED": models.MsgStatusFailed,
	"SENT":          models.MsgStatusSent,
	"DELIVERED":     models.MsgStatusDelivered,
	"READ":          models.MsgStatusRead,
}

type statusPayload struct {
	ID            string `json:"id"`
	Type          string `json:"type"       validate:"required" `
	MessageID     string `json:"messageId"`
	MessageStatus struct {
		Timestamp string `json:"timestamp"`
		Code      string `json:"code"`
	} `json:"messageStatus"`
}

// receiveStatus is our receive function for status updates
func (h *handler) receiveStatus(ctx context.Context, channel *models.Channel, r *http.Request, payload *statusPayload, in *channels.Received, clog *models.ChannelLog) error {
	if strings.ToUpper(payload.Type) != "MESSAGE_STATUS" {
		return fmt.Errorf("unsupported event type: %s", payload.Type)
	}

	msgStatus, found := statusMapping[strings.ToUpper(payload.MessageStatus.Code)]
	if !found {
		msgStatus = models.MsgStatusErrored
	}

	status := models.NewStatusUpdateByExternalID(channel, payload.MessageID, msgStatus, clog)
	in.Status(status)
	return nil
}

type mtContent struct {
	Type         string `json:"type"`
	Text         string `json:"text,omitempty"`
	FileURL      string `json:"fileUrl,omitempty"`
	FileMimeType string `json:"fileMimeType,omitempty"`
	FileCaption  string `json:"fileCaption,omitempty"`
	FileName     string `json:"fileName,omitempty"`
}

type mtPayload struct {
	From     string      `json:"from"`
	To       string      `json:"to"`
	Contents []mtContent `json:"contents"`
}

func (h *handler) Send(ctx context.Context, msg *models.MsgOut, res *channels.SendResult, clog *models.ChannelLog) error {
	channel := msg.Channel()
	token := channel.StringConfigForKey(models.ConfigAPIKey, "")
	if token == "" {
		return channels.ErrChannelConfig
	}

	payload := mtPayload{
		From: strings.TrimLeft(channel.Address(), "+"),
		To:   strings.TrimLeft(msg.URN().Path(), "+"),
	}
	text := ""
	if channel.ChannelType() == "ZVW" {
		for _, attachment := range msg.Attachments() {
			attType, attURL := handlers.SplitAttachment(attachment)
			payload.Contents = append(payload.Contents, mtContent{
				Type:         "file",
				FileURL:      attURL,
				FileMimeType: attType,
			})

		}
		text = msg.Text()

	} else if channel.ChannelType() == "ZVS" {
		text = handlers.GetTextAndAttachments(msg)
	}

	msgParts := make([]string, 0)
	if text != "" {
		msgParts = handlers.SplitMsgByChannel(channel, text, maxMsgLength)
	}

	for _, msgPart := range msgParts {
		payload.Contents = append(payload.Contents, mtContent{
			Type: "text",
			Text: msgPart,
		})
	}

	jsonBody := jsonx.MustMarshal(payload)
	sendURL := whatsappSendURL
	if channel.ChannelType() == "ZVS" {
		sendURL = smsSendURL
	}

	req, err := http.NewRequest(http.MethodPost, sendURL, bytes.NewReader(jsonBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-API-TOKEN", token)

	resp, respBody, err := h.RequestHTTP(req, clog)
	cost := 1
	if channel.ChannelType() == "ZVS" {
		cost = 0
		for _, msgPart := range msgParts {
			cost += gsm7.Segments(msgPart)
		}
	}
	res.AddCost(max(cost, 1))
	if err := handlers.ErrorFromResponse(resp, err); err != nil {
		return err
	}

	externalID, err := jsonparser.GetString(respBody, "id")
	if err != nil {
		return channels.ErrResponseContent
	}
	res.AddExternalID(externalID)
	return nil
}
