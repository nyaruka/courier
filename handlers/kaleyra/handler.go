// API docs: https://developers.kaleyra.io/docs/send-a-text-message-through-whatsapp
package kaleyra

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/nyaruka/courier/v26/core/channels"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/handlers"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/gocommon/urns"
)

const (
	configAccountSID = "account_sid"

	baseURL = "https://api.kaleyra.io"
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
	h := &handler{handlers.NewBaseHandler(rt, models.ChannelType("KWA"), "Kaleyra WhatsApp")}

	r.AddReceive(h, http.MethodGet, "receive", channels.ReceiveKindMsg, handlers.FormPayload(h.receiveMessage))
	r.AddReceive(h, http.MethodGet, "status", channels.ReceiveKindStatus, handlers.FormPayload(h.receiveStatus))
	return h
}

type moMsgForm struct {
	CreatedAt string `name:"created_at"`
	Type      string `name:"type"`
	From      string `name:"from" validate:"required"`
	Name      string `name:"name"`
	Body      string `name:"body"`
	MediaURL  string `name:"media_url"`
}

type moStatusForm struct {
	ID     string `name:"id"     validate:"required"`
	Status string `name:"status" validate:"required"`
}

// receiveMessage is our receive function for incoming messages
func (h *handler) receiveMessage(ctx context.Context, channel *models.Channel, r *http.Request, form *moMsgForm, in *channels.Received, clog *models.ChannelLog) error {
	// invalid type? ignore this
	if form.Type != "text" && form.Type != "image" && form.Type != "video" && form.Type != "voice" && form.Type != "document" {
		return channels.Ignore("ignoring request, unknown message type")
	}
	// check empty content
	if form.Body == "" && form.MediaURL == "" {
		return errors.New("no text or media")
	}

	// build urn
	urn, err := urns.New(urns.WhatsApp, form.From)
	if err != nil {
		return errors.New("invalid whatsapp id")
	}

	// parse created_at timestamp
	ts, err := strconv.ParseInt(form.CreatedAt, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid created_at: %s", form.CreatedAt)
	}

	// build msg
	date := time.Unix(ts, 0).UTC()
	msg := models.NewIncomingMsg(channel, urn, form.Body, "", clog).WithReceivedOn(date).WithContactName(form.Name)

	if form.MediaURL != "" {
		msg.WithAttachment(form.MediaURL)
	}

	in.Msg(msg)
	return nil
}

var statusMapping = map[string]models.MsgStatus{
	"0":         models.MsgStatusFailed,
	"sent":      models.MsgStatusWired,
	"delivered": models.MsgStatusDelivered,
	"read":      models.MsgStatusRead,
}

// receiveStatus is our receive function for status updates
func (h *handler) receiveStatus(ctx context.Context, channel *models.Channel, r *http.Request, form *moStatusForm, in *channels.Received, clog *models.ChannelLog) error {
	// unknown status? ignore this
	msgStatus, found := statusMapping[form.Status]
	if !found {
		return channels.Ignore("unknown status: %s", form.Status)
	}

	in.Status(models.NewStatusUpdateByExternalID(channel, form.ID, msgStatus, clog))
	return nil
}

func (h *handler) Send(ctx context.Context, msg *models.MsgOut, res *channels.SendResult, clog *models.ChannelLog) error {
	accountSID := msg.Channel().StringConfigForKey(configAccountSID, "")
	apiKey := msg.Channel().StringConfigForKey(models.ConfigAPIKey, "")

	if accountSID == "" || apiKey == "" {
		return channels.ErrChannelConfig
	}

	sendURL := fmt.Sprintf("%s/v1/%s/messages", baseURL, accountSID)
	var kwaResp *http.Response
	var kwaRespBody []byte
	var kwaErr error

	// make multipart form requests if we have attachments, the kaleyra api doesn't supports media url nor media upload before send
	if len(msg.Attachments()) > 0 {
	attachmentsLoop:
		for i, attachment := range msg.Attachments() {
			_, attachmentURL := handlers.SplitAttachment(attachment)

			// download media
			req, _ := http.NewRequest(http.MethodGet, attachmentURL, nil)
			resp, attBody, err := h.RequestHTTP(req, clog)
			if err != nil || resp.StatusCode/100 != 2 {
				kwaErr = errors.New("unable to fetch media")
				break
			}

			// create media part
			tokens := strings.Split(attachmentURL, "/")
			fileName := tokens[len(tokens)-1]
			body := &bytes.Buffer{}
			writer := multipart.NewWriter(body)
			part, err := writer.CreateFormFile("media", fileName)
			_, err = io.Copy(part, bytes.NewReader(attBody))
			if err != nil {
				clog.RawError(err)
				kwaErr = err
				break
			}

			// fill base values
			baseForm := h.newSendForm(msg.Channel(), "media", msg.URN().Path())
			if i == 0 {
				baseForm["caption"] = msg.Text()
			}
			for k, v := range baseForm {
				part, err := writer.CreateFormField(k)
				if err != nil {
					clog.RawError(err)
					kwaErr = err
					break attachmentsLoop
				}

				_, err = part.Write([]byte(v))
				if err != nil {
					clog.RawError(err)
					kwaErr = err
					break attachmentsLoop
				}
			}

			writer.Close()

			// send multipart form
			req, _ = http.NewRequest(http.MethodPost, sendURL, body)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			kwaResp, kwaRespBody, kwaErr = h.RequestHTTP(req, clog)
			res.AddCost(1)

			// don't send any more attachments once one has failed
			if handlers.ErrorFromResponse(kwaResp, kwaErr) != nil {
				break
			}
		}
	} else {
		form := url.Values{}
		baseForm := h.newSendForm(msg.Channel(), "text", msg.URN().Path())
		baseForm["body"] = msg.Text()
		// checks if the message has a valid url to activate the preview
		if handlers.IsURL(msg.Text()) {
			baseForm["preview_url"] = "true"
		}
		for k, v := range baseForm {
			form.Set(k, v)
		}

		req, _ := http.NewRequest(http.MethodPost, sendURL, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		kwaResp, kwaRespBody, kwaErr = h.RequestHTTP(req, clog)
		res.AddCost(1)
	}

	if err := handlers.ErrorFromResponse(kwaResp, kwaErr); err != nil {
		return err
	}

	// record external id from the last sent msg request
	externalID, err := jsonparser.GetString(kwaRespBody, "id")
	if err != nil {
		clog.Error(models.ErrorResponseValueMissing("id"))
	} else {
		res.AddExternalID(externalID)
	}

	return nil
}

func (h *handler) newSendForm(channel *models.Channel, msgType, toContact string) map[string]string {
	callbackDomain := channel.CallbackDomain(h.Runtime().Config.Domain)
	statusURL := fmt.Sprintf("https://%s/c/kwa/%s/status", callbackDomain, channel.UUID())

	return map[string]string{
		"api-key":      channel.StringConfigForKey(models.ConfigAPIKey, ""),
		"channel":      "WhatsApp",
		"from":         channel.Address(),
		"callback_url": statusURL,
		"type":         msgType,
		"to":           toContact,
	}
}
