// API docs: https://developer.vonage.com/en/api/sms
package nexmo

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/nyaruka/courier/v26/core/channels"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/handlers"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/gocommon/gsm7"
	"github.com/nyaruka/gocommon/urns"

	"github.com/buger/jsonparser"
)

const (
	configNexmoAPIKey        = "nexmo_api_key"
	configNexmoAPISecret     = "nexmo_api_secret"
	configNexmoAppID         = "nexmo_app_id"
	configNexmoAppPrivateKey = "nexmo_app_private_key"

	sendURL = "https://rest.nexmo.com/sms/json"
)

var (
	maxMsgLength = 1600
	throttledRE  = regexp.MustCompile(`.*Throughput Rate Exceeded - please wait \[ (\d+) \] and retry.*`)

	// https://developer.vonage.com/messaging/sms/guides/troubleshooting-sms#sms-api-error-codes
	sendErrorCodes = map[int]string{
		1:  "Throttled",
		2:  "Missing Parameters",
		3:  "Invalid Parameters",
		4:  "Invalid Credentials",
		5:  "Internal Error",
		6:  "Invalid Message",
		7:  "Number Barred",
		8:  "Partner Account Barred",
		9:  "Partner Quota Violation",
		10: "Too Many Existing Binds",
		11: "Account Not Enabled For HTTP",
		12: "Message Too Long",
		14: "Invalid Signature",
		15: "Invalid Sender Address",
		22: "Invalid Network Code",
		23: "Invalid Callback URL",
		29: "Non-Whitelisted Destination",
		32: "Signature And API Secret Disallowed",
		33: "Number De-activated",
	}

	// https://developer.vonage.com/messaging/sms/guides/delivery-receipts#dlr-error-codes
	dlrErrorCodes = map[int]string{
		1:  "Unknown",
		2:  "Absent Subscriber - Temporary",
		3:  "Absent Subscriber - Permanent",
		4:  "Call Barred by User",
		5:  "Portability Error",
		6:  "Anti-Spam Rejection",
		7:  "Handset Busy",
		8:  "Network Error",
		9:  "Illegal Number",
		10: "Illegal Message",
		11: "Unroutable",
		12: "Destination Unreachable",
		13: "Subscriber Age Restriction",
		14: "Number Blocked by Carrier",
		15: "Prepaid Insufficient Funds",
		16: "Gateway Quota Exceeded",
		50: "Entity Filter",
		51: "Header Filter",
		52: "Content Filter",
		53: "Consent Filter",
		54: "Regulation Error",
		99: "General Error",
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
	h := &handler{handlers.NewBaseHandler(rt, models.ChannelType("NX"), "Nexmo", handlers.WithRedactConfigKeys(configNexmoAPISecret, configNexmoAppPrivateKey))}

	r.AddReceive(h, http.MethodGet, "receive", channels.ReceiveKindMsg, h.receiveMessage)
	r.AddReceive(h, http.MethodPost, "receive", channels.ReceiveKindMsg, h.receiveMessage)
	r.AddReceive(h, http.MethodPost, "status", channels.ReceiveKindStatus, h.receiveStatus)
	r.AddReceive(h, http.MethodGet, "status", channels.ReceiveKindStatus, h.receiveStatus)
	return h
}

// https://developer.vonage.com/messaging/sms/guides/delivery-receipts
type statusForm struct {
	To        string `name:"to"`
	MessageID string `name:"messageId"`
	Status    string `name:"status"`
	ErrCode   int    `name:"err-code"`
}

var statusMappings = map[string]models.MsgStatus{
	"failed":    models.MsgStatusFailed,
	"expired":   models.MsgStatusFailed,
	"rejected":  models.MsgStatusFailed,
	"buffered":  models.MsgStatusSent,
	"accepted":  models.MsgStatusSent,
	"unknown":   models.MsgStatusWired,
	"delivered": models.MsgStatusDelivered,
}

// receiveStatus is our receive function for status updates
func (h *handler) receiveStatus(ctx context.Context, channel *models.Channel, r *http.Request, in *channels.Received, clog *models.ChannelLog) error {
	// this one decodes for itself rather than using FormPayload, because it tolerates a partial decode - it
	// checks the fields it needs below and ignores the request if they're missing. Answering a decode failure
	// as an error instead would have Vonage retry a body we can never parse, once a minute for 24 hours, so
	// the failure is recorded on the log rather than returned.
	form := &statusForm{}
	if err := handlers.DecodeAndValidateForm(form, r); err != nil {
		clog.Error(models.ErrorRequestUnparseable(err))
	}

	if form.MessageID == "" {
		return channels.Ignore("no messageId parameter, ignored")
	}

	msgStatus, found := statusMappings[form.Status]
	if !found {
		return channels.Ignore("ignoring unknown status report")
	}

	if form.ErrCode != 0 {
		clog.Error(models.ErrorExternal("dlr:"+strconv.Itoa(form.ErrCode), dlrErrorCodes[form.ErrCode]))
	}

	status := models.NewStatusUpdateByExternalID(channel, form.MessageID, msgStatus, clog)

	in.Status(status)
	return nil
}

type moForm struct {
	To        string `name:"to"`
	From      string `name:"msisdn"`
	Text      string `name:"text"`
	MessageID string `name:"messageId"`
}

// receiveMessage is our receive function for incoming messages
func (h *handler) receiveMessage(ctx context.Context, channel *models.Channel, r *http.Request, in *channels.Received, clog *models.ChannelLog) error {
	// decodes for itself for the same reason as receiveStatus above
	form := &moForm{}
	if err := handlers.DecodeAndValidateForm(form, r); err != nil {
		clog.Error(models.ErrorRequestUnparseable(err))
	}

	if form.To == "" {
		return channels.Ignore("no to parameter, ignored")
	}

	// create our URN
	urn, err := urns.ParsePhone(form.From, channel.Country(), true, false)
	if err != nil {
		return err
	}

	msg := models.NewIncomingMsg(channel, urn, form.Text, form.MessageID, clog)
	in.Msg(msg)
	return nil
}

func (h *handler) Send(ctx context.Context, msg *models.MsgOut, res *channels.SendResult, clog *models.ChannelLog) error {

	nexmoAPIKey := msg.Channel().StringConfigForKey(configNexmoAPIKey, "")
	nexmoAPISecret := msg.Channel().StringConfigForKey(configNexmoAPISecret, "")
	if nexmoAPIKey == "" || nexmoAPISecret == "" {
		return channels.ErrChannelConfig
	}

	// build our callback URL
	callbackDomain := msg.Channel().CallbackDomain(h.Runtime().Config.Domain)
	callbackURL := fmt.Sprintf("https://%s/c/nx/%s/status", callbackDomain, msg.Channel().UUID())

	text := handlers.GetTextAndAttachments(msg)

	textType := "text"
	if !gsm7.IsValid(text) {
		textType = "unicode"
	}

	parts := handlers.SplitMsgByChannel(msg.Channel(), text, maxMsgLength)
	for _, part := range parts {
		form := url.Values{
			"api_key":           []string{nexmoAPIKey},
			"api_secret":        []string{nexmoAPISecret},
			"from":              []string{strings.TrimPrefix(msg.Channel().Address(), "+")},
			"to":                []string{strings.TrimPrefix(msg.URN().Path(), "+")},
			"text":              []string{part},
			"status-report-req": []string{"1"},
			"callback":          []string{callbackURL},
			"type":              []string{textType},
		}

		var resp *http.Response
		var respBody []byte
		var requestErr error

		for i := 0; i < 3; i++ {
			req, err := http.NewRequest(http.MethodPost, sendURL, strings.NewReader(form.Encode()))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

			resp, respBody, requestErr = h.RequestHTTP(req, clog)
			res.AddCost(gsm7.Segments(part))
			matched := throttledRE.FindAllStringSubmatch(string(respBody), -1)
			if len(matched) > 0 && len(matched[0]) > 0 {
				return channels.ErrConnectionThrottled
			} else {
				break
			}
		}

		if err := handlers.ErrorFromResponse(resp, requestErr); err != nil {
			return err
		}

		nexmoStatus, err := jsonparser.GetString(respBody, "messages", "[0]", "status")
		errCode, _ := strconv.Atoi(nexmoStatus)
		if err != nil || nexmoStatus != "0" {
			return channels.ErrFailedWithReason("send:"+nexmoStatus, sendErrorCodes[errCode])
		}

		externalID, err := jsonparser.GetString(respBody, "messages", "[0]", "message-id")
		if err == nil {
			res.AddExternalID(externalID)
		}

	}

	return nil
}
