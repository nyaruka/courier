// API docs: https://docs-latam.messaging.sinch.com/technical-documentation/api-and-integrations/sms-api
package wavy

import (
	"bytes"
	"context"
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

const sendURL = "https://api-messaging.wavy.global/v1/send-sms"

type handler struct {
	handlers.BaseHandler
}

// ReportsStatus declares that the provider reports on sent messages
func (h *handler) ReportsStatus(*models.Channel) bool {
	return true
}

func newHandler(rt *runtime.Runtime, r *channels.Routes) channels.Handler {
	h := &handler{handlers.NewBaseHandler(rt, models.ChannelType("WV"), "Wavy")}

	r.AddReceive(h, http.MethodPost, "receive", channels.ReceiveKindMsg, handlers.JSONPayload(h.receiveMessage))
	r.AddReceive(h, http.MethodPost, "sent", channels.ReceiveKindStatus, handlers.JSONPayload(h.receiveSentStatus))
	r.AddReceive(h, http.MethodPost, "delivered", channels.ReceiveKindStatus,
		handlers.JSONPayload(h.receiveDeliveredStatus))
	return h
}

func init() {
	channels.RegisterHandler(newHandler)
}

var statusMapping = map[int]models.MsgStatus{
	2:   models.MsgStatusSent,
	4:   models.MsgStatusDelivered,
	101: models.MsgStatusFailed,
	102: models.MsgStatusFailed,
	103: models.MsgStatusFailed,
	104: models.MsgStatusSent,
	201: models.MsgStatusFailed,
	202: models.MsgStatusFailed,
	203: models.MsgStatusFailed,
	204: models.MsgStatusFailed,
	205: models.MsgStatusFailed,
	207: models.MsgStatusFailed,
	301: models.MsgStatusErrored,
}

type sentStatusPayload struct {
	CollerationID  string `json:"correlationId"    validate:"required"`
	SentStatusCode int    `json:"sentStatusCode"   validate:"required"`
}

// receiveSentStatus is our receive function for the sent callback, which Wavy delivers separately from the
// delivered one below
func (h *handler) receiveSentStatus(ctx context.Context, channel *models.Channel, r *http.Request, payload *sentStatusPayload, in *channels.Received, clog *models.ChannelLog) error {
	msgStatus, found := statusMapping[payload.SentStatusCode]
	if !found {
		return handlers.UnknownStatusError(statusMapping, payload.SentStatusCode)
	}

	status := models.NewStatusUpdateByExternalID(channel, payload.CollerationID, msgStatus, clog)
	in.Status(status)
	return nil
}

type deliveredStatusPayload struct {
	CollerationID       string `json:"correlationId"          validate:"required"`
	DeliveredStatusCode int    `json:"deliveredStatusCode"    validate:"required"`
}

// receiveDeliveredStatus is our receive function for the delivered callback, which carries a different payload
// from the sent one above
func (h *handler) receiveDeliveredStatus(ctx context.Context, channel *models.Channel, r *http.Request, payload *deliveredStatusPayload, in *channels.Received, clog *models.ChannelLog) error {
	msgStatus, found := statusMapping[payload.DeliveredStatusCode]
	if !found {
		return handlers.UnknownStatusError(statusMapping, payload.DeliveredStatusCode)
	}

	status := models.NewStatusUpdateByExternalID(channel, payload.CollerationID, msgStatus, clog)
	in.Status(status)
	return nil
}

type moPayload struct {
	ID        string `json:"id"            validate:"required"`
	From      string `json:"source"        validate:"required"`
	To        string `json:"shortCode"     validate:"required"`
	Message   string `json:"messageText"   validate:"required"`
	Timestamp int64  `json:"receivedAt"    validate:"required"`
}

// receiveMessage is our receive function for incoming messages
func (h *handler) receiveMessage(ctx context.Context, channel *models.Channel, r *http.Request, payload *moPayload, in *channels.Received, clog *models.ChannelLog) error {
	date := time.Unix(0, int64(payload.Timestamp*1000000)).UTC()

	// create our URN
	urn, err := urns.ParsePhone(payload.From, channel.Country(), true, false)
	if err != nil {
		return err
	}
	// build our msg
	msg := models.NewIncomingMsg(channel, urn, payload.Message, payload.ID, clog).WithReceivedOn(date.UTC())

	in.Msg(msg)
	return nil

}

type mtPayload struct {
	Destination string `json:"destination"`
	Message     string `json:"messageText"`
}

func (h *handler) Send(ctx context.Context, msg *models.MsgOut, res *channels.SendResult, clog *models.ChannelLog) error {
	username := msg.Channel().StringConfigForKey(models.ConfigUsername, "")
	token := msg.Channel().StringConfigForKey(models.ConfigAuthToken, "")
	if username == "" || token == "" {
		return channels.ErrChannelConfig
	}

	payload := mtPayload{}
	payload.Destination = strings.TrimPrefix(msg.URN().Path(), "+")
	payload.Message = handlers.GetTextAndAttachments(msg)

	jsonPayload := jsonx.MustMarshal(payload)

	req, err := http.NewRequest(http.MethodPost, sendURL, bytes.NewReader(jsonPayload))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("username", username)
	req.Header.Set("authenticationtoken", token)

	resp, respBody, err := h.RequestHTTP(req, clog)
	res.AddCost(gsm7.Segments(payload.Message))
	if err := handlers.ErrorFromResponse(resp, err); err != nil {
		return err
	}

	externalID, _ := jsonparser.GetString(respBody, "id")
	if externalID != "" {
		res.AddExternalID(externalID)
	}

	return nil
}
