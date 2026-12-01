package highconnection

import (
	"context"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"time"
	"unicode/utf16"

	"github.com/nyaruka/courier/v26/core/channels"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/handlers"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/gocommon/dates"
	"github.com/nyaruka/gocommon/urns"
)

const sendURL = "https://highpushfastapi-v2.hcnx.eu/api"

var maxMsgLength = 1500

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
	h := &handler{handlers.NewBaseHandler(rt, models.ChannelType("HX"), "High Connection")}

	r.AddReceive(h, http.MethodPost, "receive", channels.ReceiveKindMsg, handlers.FormPayload(h.receiveMessage))
	r.AddReceive(h, http.MethodGet, "status", channels.ReceiveKindStatus, handlers.FormPayload(h.receiveStatus))
	return h
}

type moForm struct {
	ID          int64  `name:"ID"`
	To          string `name:"TO"              validate:"required"`
	From        string `name:"FROM"            validate:"required"`
	Message     string `name:"MESSAGE"`
	ReceiveDate string `name:"RECEPTION_DATE"`
}

// receiveMessage is our receive function for incoming messages
func (h *handler) receiveMessage(ctx context.Context, channel *models.Channel, r *http.Request, form *moForm, in *channels.Received, clog *models.ChannelLog) error {
	date := dates.Now()
	if form.ReceiveDate != "" {
		var err error
		date, err = time.Parse("2006-01-02T15:04:05", form.ReceiveDate)
		if err != nil {
			return err
		}
	}

	// create our URN
	urn, err := urns.ParsePhone(form.From, channel.Country(), true, false)
	if err != nil {
		return err
	}

	// Hign connection URL encodes escapes ISO 8859 escape sequences
	text, _ := url.QueryUnescape(form.Message)
	// decode from ISO 8859
	text = mime.BEncoding.Encode("ISO-8859-1", text)
	text, _ = new(mime.WordDecoder).DecodeHeader(text)

	msgID := ""
	if form.ID != 0 {
		msgID = strconv.FormatInt(form.ID, 10)
	}

	// build our Message
	msg := models.NewIncomingMsg(channel, urn, text, msgID, clog).WithReceivedOn(date.UTC())

	in.Msg(msg)
	return nil
}

type statusForm struct {
	RetID  string `name:"ret_id" validate:"uuid,required"`
	Status int    `name:"status" validate:"required"`
}

var statusMapping = map[int]models.MsgStatus{
	2:  models.MsgStatusFailed,
	4:  models.MsgStatusSent,
	6:  models.MsgStatusDelivered,
	11: models.MsgStatusFailed,
	12: models.MsgStatusFailed,
	13: models.MsgStatusFailed,
	14: models.MsgStatusFailed,
	15: models.MsgStatusFailed,
	16: models.MsgStatusFailed,
}

// receiveStatus is our receive function for status updates
func (h *handler) receiveStatus(ctx context.Context, channel *models.Channel, r *http.Request, form *statusForm, in *channels.Received, clog *models.ChannelLog) error {
	msgStatus, found := statusMapping[form.Status]
	if !found {
		return handlers.UnknownStatusError(statusMapping, form.Status)
	}

	status := models.NewStatusUpdate(channel, models.MsgUUID(form.RetID), msgStatus, clog).AsSinglePart()
	in.Status(status)
	return nil
}

func (h *handler) Send(ctx context.Context, msg *models.MsgOut, res *channels.SendResult, clog *models.ChannelLog) error {
	username := msg.Channel().StringConfigForKey(models.ConfigUsername, "")
	password := msg.Channel().StringConfigForKey(models.ConfigPassword, "")
	if username == "" || password == "" {
		return channels.ErrChannelConfig
	}

	callbackDomain := msg.Channel().CallbackDomain(h.Runtime().Config.Domain)
	statusURL := fmt.Sprintf("https://%s/c/hx/%s/status", callbackDomain, msg.Channel().UUID())
	receiveURL := fmt.Sprintf("https://%s/c/hx/%s/receive", callbackDomain, msg.Channel().UUID())

	parts := handlers.SplitMsgByChannel(msg.Channel(), handlers.GetTextAndAttachments(msg), maxMsgLength)

	var flowName string
	if msg.Flow() != nil {
		flowName = msg.Flow().Name
	}

	for _, part := range parts {
		form := url.Values{
			"accountid":  []string{username},
			"password":   []string{password},
			"text":       []string{part},
			"to":         []string{msg.URN().Path()},
			"ret_id":     []string{string(msg.UUID())},
			"datacoding": []string{"8"},
			"user_data":  []string{flowName},
			"ret_url":    []string{statusURL},
			"ret_mo_url": []string{receiveURL},
		}

		msgURL, _ := url.Parse(sendURL)
		msgURL.RawQuery = form.Encode()

		req, err := http.NewRequest(http.MethodPost, msgURL.String(), nil)
		if err != nil {
			return err
		}

		resp, _, err := h.RequestHTTP(req, clog)
		res.AddCost(ucs2Segments(part))
		if err := handlers.ErrorFromResponse(resp, err); err != nil {
			return err
		}
	}

	return nil
}

// we always send as UCS-2, so even GSM7 text uses the shorter UCS-2 segments, which are measured in UTF-16 code units
func ucs2Segments(text string) int {
	if n := len(utf16.Encode([]rune(text))); n > 70 {
		return (n + 66) / 67
	}
	return 1
}
