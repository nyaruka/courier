// API docs: https://developers.messagebird.com/api/sms-messaging/
package messagebird

/*
 * Handler for MessageBird
 */
import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"

	"net/http"
	"time"

	"github.com/buger/jsonparser"
	"github.com/golang-jwt/jwt/v5"
	"github.com/nyaruka/courier/v26/core/channels"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/handlers"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/gocommon/gsm7"
	"github.com/nyaruka/gocommon/jsonx"
	"github.com/nyaruka/gocommon/urns"
	"github.com/nyaruka/gocommon/uuids"
)

const (
	smsURL                    = "https://rest.messagebird.com/messages"
	mmsURL                    = "https://rest.messagebird.com/mms"
	signatureHeader           = "Messagebird-Signature-Jwt"
	maxRequestBodyBytes int64 = 1024 * 1024
	// error code messagebird returns when a contact has sent "stop"
	errorStopped = 103
)

type Message struct {
	Recipients []string `json:"recipients"`
	Reference  string   `json:"reference,omitempty"`
	Originator string   `json:"originator"`
	Subject    string   `json:"subject,omitempty"`
	Body       string   `json:"body,omitempty"`
	MediaURLs  []string `json:"mediaUrls,omitempty"`
}

// the decoder is configured to read `name` tags, so these have to be `name` rather than the `schema` that
// gorilla/schema uses by default - tagged the other way they're inert, and the field names alone are what
// the form gets matched against
type ReceivedStatus struct {
	ID              string    `name:"id"`
	Reference       string    `name:"reference"`
	Recipient       string    `name:"recipient"`
	Status          string    `name:"status"`
	StatusReason    string    `name:"statusReason"`
	StatusDatetime  time.Time `name:"statusDatetime"`
	StatusErrorCode int       `name:"statusErrorCode"`
}

var statusMapping = map[string]models.MsgStatus{
	"scheduled":       models.MsgStatusSent,
	"delivery_failed": models.MsgStatusFailed,
	"sent":            models.MsgStatusSent,
	"buffered":        models.MsgStatusSent,
	"delivered":       models.MsgStatusDelivered,
	"expired":         models.MsgStatusFailed,
}

type formMessage struct {
	ID              string   `name:"id"`
	MID             string   `name:"mid"`       //shortcode only
	Shortcode       string   `name:"shortcode"` //shortcode only
	Recipient       string   `name:"recipient"` //non-shortcode only
	Originator      string   `name:"originator" validate:"required"`
	Body            string   `name:"body"`
	MediaURLs       []string `name:"mediaUrls"`
	MessageBody     string   `name:"message"` //shortcode only
	CreatedDatetime string   `name:"createdDatetime"`
	ReceiveDatetime string   `name:"receive_datetime"` //shortcode only
}

func init() {
	channels.RegisterHandler(newHandler("MBD", "Messagebird", true))
}

type handler struct {
	handlers.BaseHandler
	validateSignatures bool
}

// ReportsStatus declares that the provider reports on sent messages
func (h *handler) ReportsStatus(*models.Channel) bool {
	return true
}

func newHandler(channelType models.ChannelType, name string, validateSignatures bool) channels.NewHandlerFunc {
	return func(rt *runtime.Runtime, r *channels.Routes) channels.Handler {
		h := &handler{handlers.NewBaseHandler(rt, channelType, name), validateSignatures}
		r.AddReceive(h, http.MethodPost, "receive", channels.ReceiveKindMsg, h.receiveMessage)
		r.AddReceive(h, http.MethodGet, "status", channels.ReceiveKindStatus, h.receiveStatus)
		return h
	}
}

// this one decodes for itself rather than using FormPayload, because it tolerates a partial decode - a field
// we can't convert costs us that field rather than the whole report, and the failure is recorded on the log
// rather than answered. Answering it as an error instead would have MessageBird retry a body we can never
// parse, and an endpoint that keeps failing is eventually paused at their end.
func (h *handler) receiveStatus(ctx context.Context, channel *models.Channel, r *http.Request, in *channels.Received, clog *models.ChannelLog) error {
	receivedStatus := &ReceivedStatus{}
	if err := handlers.DecodeAndValidateForm(receivedStatus, r); err != nil {
		clog.Error(models.ErrorRequestUnparseable(err))
	}

	// a callback carrying no status at all - a URL check, typically - is asking nothing of us
	if receivedStatus.Status == "" {
		return channels.Ignore("no msg status, ignoring")
	}

	msgStatus, found := statusMapping[receivedStatus.Status]
	if !found {
		return handlers.UnknownStatusError(statusMapping, receivedStatus.Status)
	}

	// without its id we can't tell which part of the message this is about
	if receivedStatus.ID == "" {
		return channels.Ignore("no msg id, ignoring")
	}

	// if the message id was passed explicitely, use that
	var status *models.StatusUpdate
	if receivedStatus.Reference != "" {
		if !uuids.Is(receivedStatus.Reference) {
			slog.Error("error converting Messagebird status reference to UUID", "uuid", receivedStatus.Reference)
		} else {
			status = models.NewStatusUpdate(channel, models.MsgUUID(receivedStatus.Reference), msgStatus, clog).WithPartID(receivedStatus.ID)
		}
	}

	// if we have no status, then build it from the external (messagebird) id
	if status == nil {
		status = models.NewStatusUpdateByExternalID(channel, receivedStatus.ID, msgStatus, clog)
	}

	if receivedStatus.StatusErrorCode == errorStopped {
		urn, err := urns.ParsePhone(receivedStatus.Recipient, "", true, false)
		if err != nil {
			return err
		}
		// the contact has asked to stop, which we record alongside the status that told us
		in.Event(models.NewChannelEvent(channel, models.EventTypeStopContact, urn, clog))
		clog.Error(models.ErrorExternal(fmt.Sprint(receivedStatus.StatusErrorCode), "Contact has sent 'stop'"))
	}

	in.Status(status)

	return nil
}

func (h *handler) receiveMessage(ctx context.Context, channel *models.Channel, r *http.Request, in *channels.Received, clog *models.ChannelLog) error {
	if err := h.validateSignature(channel, r); err != nil {
		return channels.Unauthenticated(err)
	}

	payload := &formMessage{}
	if err := handlers.DecodeAndValidateForm(payload, r); err != nil {
		return err
	}

	text := ""
	messageID := ""
	var date time.Time
	var err error
	//chechk if shortcode or regular
	if payload.Shortcode != "" {
		text = payload.MessageBody
		messageID = payload.MID
		shortCodeDateLayout := "20060102150405"
		date, err = time.Parse(shortCodeDateLayout, payload.ReceiveDatetime)
		if err != nil {
			return fmt.Errorf("unable to parse date '%s': %v", payload.ReceiveDatetime, err)
		}
	} else {
		text = payload.Body
		messageID = payload.ID
		standardDateLayout := "2006-01-02T15:04:05+00:00"
		date, err = time.Parse(standardDateLayout, payload.CreatedDatetime)
		if err != nil {
			return fmt.Errorf("unable to parse date '%s': %v", payload.CreatedDatetime, err)
		}
	}

	// no message? ignore this
	if text == "" && len(payload.MediaURLs) == 0 {
		return errors.New("no text or media")
	}

	// create our URN
	urn, err := urns.ParsePhone(payload.Originator, channel.Country(), true, false)
	if err != nil {
		return err
	}

	// build our msg
	msg := models.NewIncomingMsg(channel, urn, text, messageID, clog).WithReceivedOn(date.UTC())

	// process any attached media
	if len(payload.MediaURLs) > 0 {
		for _, mediaURL := range payload.MediaURLs {
			msg.WithAttachment(mediaURL)
		}
	}
	in.Msg(msg)
	return nil
}

func (h *handler) Send(ctx context.Context, msg *models.MsgOut, res *channels.SendResult, clog *models.ChannelLog) error {
	authToken := msg.Channel().StringConfigForKey(models.ConfigAuthToken, "")
	if authToken == "" {
		return channels.ErrChannelConfig
	}

	user := msg.URN().Path()
	// create base payload
	payload := &Message{
		Recipients: []string{user},
		Originator: msg.Channel().Address(),
		Reference:  string(msg.UUID()),
	}
	// build message payload

	if len(msg.Text()) > 0 {
		payload.Body = msg.Text()
	}
	sendUrl := ""
	if len(msg.Attachments()) > 0 {
		sendUrl = mmsURL
	} else {
		sendUrl = smsURL
	}
	for _, attachment := range msg.Attachments() {
		_, mediaURL := handlers.SplitAttachment(attachment)
		payload.MediaURLs = append(payload.MediaURLs, mediaURL)
	}

	jsonBody := jsonx.MustMarshal(payload)

	req, err := http.NewRequest(http.MethodPost, sendUrl, bytes.NewReader(jsonBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	var bearer = "AccessKey " + authToken
	req.Header.Set("Authorization", bearer)

	resp, respBody, err := h.RequestHTTP(req, clog)
	if len(msg.Attachments()) > 0 {
		res.AddCost(1)
	} else {
		res.AddCost(gsm7.Segments(payload.Body))
	}
	if err := handlers.ErrorFromResponse(resp, err); err != nil {
		return err
	}

	externalID, err := jsonparser.GetString(respBody, "id")
	if err != nil {
		clog.Error(models.ErrorResponseValueMissing("id"))
	} else {
		res.AddExternalID(externalID)
	}

	return nil
}

func verifyToken(tokenString string, secret string) (jwt.MapClaims, error) {
	// Parse the token with the provided secret to get the claims
	token, err := jwt.Parse(tokenString, func(token *jwt.Token) (any, error) {
		// Validate the signing method
		// We only allow HS256
		// ref: https://auth0.com/blog/critical-vulnerabilities-in-json-web-token-libraries/
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("Unexpected signing method: %v", token.Header["alg"])
		}
		// Return the secret used to sign the token
		return []byte(secret), nil
	})

	if err != nil {
		return nil, err
	}

	// Check if the token is valid
	if token.Valid {
		tokenClaims := token.Claims.(jwt.MapClaims)
		return tokenClaims, nil
	}

	return nil, fmt.Errorf("Invalid token or missing payload_hash claim")
}

func calculateSignature(body []byte) string {
	preHashSignature := sha256.Sum256(body)
	return hex.EncodeToString(preHashSignature[:])
}

func (h *handler) validateSignature(c *models.Channel, r *http.Request) error {
	if !h.validateSignatures {
		return nil
	}
	headerSignature := r.Header.Get(signatureHeader)
	if headerSignature == "" {
		return fmt.Errorf("missing request signature")
	}
	configsecret := c.StringConfigForKey(models.ConfigSecret, "")
	if configsecret == "" {
		return fmt.Errorf("missing configsecret")
	}
	verifiedToken, err := verifyToken(headerSignature, configsecret)
	if err != nil {
		return err
	}
	CalledURL := fmt.Sprintf("https://%s%s", c.CallbackDomain(h.Runtime().Config.Domain), r.URL.Path)
	expectedURLHash := calculateSignature([]byte(CalledURL))
	URLHash := verifiedToken["url_hash"].(string)

	if !hmac.Equal([]byte(expectedURLHash), []byte(URLHash)) {
		return fmt.Errorf("invalid request signature, signature doesn't match expected signature for URL.")
	}

	if verifiedToken["payload_hash"] != nil {
		payloadHash := verifiedToken["payload_hash"].(string)

		body, err := handlers.ReadBody(r, maxRequestBodyBytes)
		if err != nil {
			return fmt.Errorf("unable to read request body: %s", err)
		}

		expectedSignature := calculateSignature(body)
		if !hmac.Equal([]byte(expectedSignature), []byte(payloadHash)) {
			return fmt.Errorf("invalid request signature, signature doesn't match expected signature for body.")
		}
	}

	return nil
}

// RespondMsgs writes a success response for the messages, MB expects an 'OK' body in our response
func (h *handler) RespondMsgs(ctx context.Context, w http.ResponseWriter, c *models.Channel, msgs []*models.MsgIn) error {
	w.Header().Add("Content-type", "text/plain")
	w.WriteHeader(http.StatusOK)
	_, err := w.Write([]byte("OK"))
	return err
}
