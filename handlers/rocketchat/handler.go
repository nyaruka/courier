// API docs: https://github.com/weni-ai/RCApps.RapidPro-Channel
package rocketchat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/buger/jsonparser"
	"github.com/nyaruka/courier/v26/core/channels"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/handlers"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/courier/v26/utils"
	"github.com/nyaruka/gocommon/jsonx"
	"github.com/nyaruka/gocommon/urns"
)

const (
	configBotUsername    = "bot_username"
	configAdminAuthToken = "admin_auth_token"
	configAdminUserID    = "admin_user_id"
)

func init() {
	channels.RegisterHandler(newHandler)
}

type handler struct {
	handlers.BaseHandler
}

func newHandler(rt *runtime.Runtime, r *channels.Routes) channels.Handler {
	h := &handler{handlers.NewBaseHandler(rt, models.ChannelType("RC"), "RocketChat")}

	r.AddReceive(h, http.MethodPost, "receive", channels.ReceiveKindMsg, handlers.JSONPayload(h.receiveMessage))
	return h
}

type RCAttachment struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

type moPayload struct {
	User struct {
		URN      string `json:"urn"     validate:"required"`
		Username string `json:"username"`
		FullName string `json:"full_name"`
	} `json:"user" validate:"required"`
	Text        string         `json:"text"`
	Attachments []RCAttachment `json:"attachments"`
}

// receiveMessage is our receive function for incoming messages
func (h *handler) receiveMessage(ctx context.Context, channel *models.Channel, r *http.Request, payload *moPayload, in *channels.Received, clog *models.ChannelLog) error {
	// check authorization
	secret := channel.StringConfigForKey(models.ConfigSecret, "")
	auth := r.Header.Get("Authorization")
	if secret == "" || !strings.HasPrefix(auth, "Token ") || !utils.SecretEqual(auth[6:], secret) {
		return channels.Unauthenticated(fmt.Errorf("invalid Authorization header"))
	}

	// check content empty
	if payload.Text == "" && len(payload.Attachments) == 0 {
		return errors.New("no text or attachment")
	}

	urn, err := urns.NewFromParts(urns.RocketChat.Prefix, payload.User.URN, nil, payload.User.Username)
	if err != nil {
		return err
	}

	msg := models.NewIncomingMsg(channel, urn, payload.Text, "", clog).WithContactName(payload.User.FullName)
	for _, attachment := range payload.Attachments {
		msg.WithAttachment(attachment.URL)
	}

	in.Msg(msg)
	return nil
}

// BuildAttachmentRequest download media for message attachment with RC auth_token/user_id set
func (h *handler) BuildAttachmentRequest(ctx context.Context, channel *models.Channel, attachmentURL string, clog *models.ChannelLog) (*http.Request, error) {
	adminAuthToken := channel.StringConfigForKey(configAdminAuthToken, "")
	adminUserID := channel.StringConfigForKey(configAdminUserID, "")
	if adminAuthToken == "" || adminUserID == "" {
		return nil, fmt.Errorf("missing token for RC channel")
	}

	req, _ := http.NewRequest(http.MethodGet, attachmentURL, nil)
	req.Header.Set("X-Auth-Token", adminAuthToken)
	req.Header.Set("X-User-Id", adminUserID)
	return req, nil
}

var _ channels.AttachmentRequestBuilder = (*handler)(nil)

type mtPayload struct {
	UserURN     string         `json:"user"`
	BotUsername string         `json:"bot"`
	Text        string         `json:"text,omitempty"`
	Attachments []RCAttachment `json:"attachments,omitempty"`
}

func (h *handler) Send(ctx context.Context, msg *models.MsgOut, res *channels.SendResult, clog *models.ChannelLog) error {
	baseURL := msg.Channel().StringConfigForKey(models.ConfigBaseURL, "")
	secret := msg.Channel().StringConfigForKey(models.ConfigSecret, "")
	botUsername := msg.Channel().StringConfigForKey(configBotUsername, "")
	if baseURL == "" || secret == "" || botUsername == "" {
		return channels.ErrChannelConfig
	}
	payload := &mtPayload{
		UserURN:     msg.URN().Path(),
		BotUsername: botUsername,
		Text:        msg.Text(),
	}
	for _, attachment := range msg.Attachments() {
		mimeType, url := handlers.SplitAttachment(attachment)
		payload.Attachments = append(payload.Attachments, RCAttachment{mimeType, url})
	}

	body := jsonx.MustMarshal(payload)

	req, err := http.NewRequest(http.MethodPost, baseURL+"/message", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", fmt.Sprintf("Token %s", secret))

	resp, respBody, err := h.RequestHTTP(req, clog)
	res.AddCost(1)
	if err := handlers.ErrorFromResponse(resp, err); err != nil {
		return err
	}

	msgID, err := jsonparser.GetString(respBody, "id")
	if err != nil {
		return channels.ErrResponseContent
	}
	res.AddExternalID(msgID)

	return nil
}
