// API docs: https://docs.jasminsms.com/en/latest/apis/http/index.html
package jasmin

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/nyaruka/courier/v26/core/channels"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/handlers"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/gocommon/dates"
	"github.com/nyaruka/gocommon/gsm7"
	"github.com/nyaruka/gocommon/urns"
	"golang.org/x/text/encoding/unicode"
)

var idRegex = regexp.MustCompile(`Success \"(.*)\"`)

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
	h := &handler{handlers.NewBaseHandler(rt, models.ChannelType("JS"), "Jasmin")}

	r.AddReceive(h, http.MethodPost, "receive", channels.ReceiveKindMsg, handlers.FormPayload(h.receiveMessage))
	r.AddReceive(h, http.MethodPost, "status", channels.ReceiveKindStatus, handlers.FormPayload(h.receiveStatus))
	return h
}

type statusForm struct {
	ID            string `name:"id"     validate:"required"`
	MessageStatus string `name:"message_status"`
	Delivered     int    `name:"dlvrd"`
	Err           int    `name:"err"`
}

var statusMapping = map[string]models.MsgStatus{
	"ACCEPTD": models.MsgStatusSent,
	"UNKNOWN": models.MsgStatusWired,
	"UNDELIV": models.MsgStatusFailed,
	"REJECTD": models.MsgStatusFailed,
	"EXPIRED": models.MsgStatusFailed,
	"DELETED": models.MsgStatusFailed,
	"DELIVRD": models.MsgStatusDelivered,
}

// receiveStatus is our receive function for status updates
func (h *handler) receiveStatus(ctx context.Context, c *models.Channel, r *http.Request, form *statusForm, in *channels.Received, clog *models.ChannelLog) error {
	// prefer message_status when present; otherwise require either dlvrd or err to be set
	var reqStatus models.MsgStatus
	msgStatus, found := statusMapping[form.MessageStatus]
	if found {
		reqStatus = msgStatus
	} else if form.Delivered == 1 {
		reqStatus = models.MsgStatusDelivered
	} else if form.Err == 1 {
		reqStatus = models.MsgStatusFailed
	} else {
		return fmt.Errorf("must have a known message_status or either dlvrd or err set to 1")
	}

	status := models.NewStatusUpdateByExternalID(c, form.ID, reqStatus, clog)
	in.Status(status)
	return nil
}

type moForm struct {
	Content string `name:"content"`
	Coding  string `name:"coding"   validate:"required"`
	From    string `name:"from"     validate:"required"`
	To      string `name:"to"       validate:"required"`
	ID      string `name:"id"       validate:"required"`
}

// receiveMessage is our receive function for incoming messages
func (h *handler) receiveMessage(ctx context.Context, c *models.Channel, r *http.Request, form *moForm, in *channels.Received, clog *models.ChannelLog) error {
	// create our URN
	urn, err := urns.ParsePhone(form.From, c.Country(), true, false)
	if err != nil {
		return err
	}

	// Decode from GSM7 if required
	text := string(form.Content)
	if form.Coding == "0" {
		text = gsm7.Decode([]byte(form.Content))
	}

	// build our msg
	msg := models.NewIncomingMsg(c, urn, text, form.ID, clog).WithReceivedOn(dates.Now().UTC())

	in.Msg(msg)
	return nil
}

func (h *handler) RespondMsgs(ctx context.Context, w http.ResponseWriter, c *models.Channel, msgs []*models.MsgIn) error {
	return writeJasminACK(w)
}

func (h *handler) RespondStatuses(ctx context.Context, w http.ResponseWriter, c *models.Channel, statuses []*models.StatusUpdate) error {
	return writeJasminACK(w)
}

func (h *handler) RespondIgnored(ctx context.Context, w http.ResponseWriter, details string) error {
	return writeJasminACK(w)
}

func writeJasminACK(w http.ResponseWriter) error {
	w.WriteHeader(200)
	_, err := fmt.Fprint(w, "ACK/Jasmin")
	return err
}

func (h *handler) Send(ctx context.Context, msg *models.MsgOut, res *channels.SendResult, clog *models.ChannelLog) error {
	username := msg.Channel().StringConfigForKey(models.ConfigUsername, "")
	password := msg.Channel().StringConfigForKey(models.ConfigPassword, "")
	sendURL := msg.Channel().StringConfigForKey(models.ConfigSendURL, "")
	if username == "" || password == "" || sendURL == "" {
		return channels.ErrChannelConfig
	}

	callbackDomain := msg.Channel().CallbackDomain(h.Runtime().Config.Domain)
	dlrURL := fmt.Sprintf("https://%s/c/js/%s/status", callbackDomain, msg.Channel().UUID())

	// build our request
	form := url.Values{
		"username":   []string{username},
		"password":   []string{password},
		"from":       []string{strings.TrimPrefix(msg.Channel().Address(), "+")},
		"to":         []string{strings.TrimPrefix(msg.URN().Path(), "+")},
		"dlr":        []string{"yes"},
		"dlr-url":    []string{dlrURL},
		"dlr-level":  []string{"2"},
		"dlr-method": []string{http.MethodPost},
		"coding":     []string{"0"},
	}

	// if we are smart, first try to convert to GSM7 chars
	text := handlers.GetTextAndAttachments(msg)
	replaced := gsm7.ReplaceSubstitutions(text)
	if gsm7.IsValid(replaced) {
		text = replaced
		form["content"] = []string{text}
	} else {
		form["coding"] = []string{"8"}

		encoder := unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM).NewEncoder()
		utf16beBytes, err := encoder.Bytes([]byte(text))
		if err != nil {
			return err
		}

		form["hex-content"] = []string{string(hex.EncodeToString(utf16beBytes))}
	}

	fullURL, _ := url.Parse(sendURL)
	fullURL.RawQuery = form.Encode()

	req, err := http.NewRequest(http.MethodGet, fullURL.String(), nil)
	if err != nil {
		return err
	}

	resp, respBody, err := h.RequestHTTP(req, clog)
	res.AddCost(gsm7.Segments(text))
	if err := handlers.ErrorFromResponse(resp, err); err != nil {
		return err
	}

	// try to read our external id out
	matches := idRegex.FindSubmatch(respBody)
	if len(matches) == 2 {
		res.AddExternalID(string(matches[1]))
	}

	return nil
}
