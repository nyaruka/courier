// API docs: https://developers.m-target.com/
package mtarget

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/buger/jsonparser"
	"github.com/gomodule/redigo/redis"
	"github.com/nyaruka/courier/v26/core/channels"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/handlers"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/gocommon/dates"
	"github.com/nyaruka/gocommon/gsm7"
	"github.com/nyaruka/gocommon/urns"
)

const sendURL = "https://api-public.mtarget.fr/messages"

var maxMsgLength = 765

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
	h := &handler{handlers.NewBaseHandler(rt, models.ChannelType("MT"), "Mtarget")}

	r.AddReceive(h, http.MethodPost, "receive", channels.ReceiveKindMsg, h.receiveMessage)

	statusHandler := handlers.NewExternalIDStatusHandler(statusMapping, "MsgId", "Status")
	r.AddReceive(h, http.MethodPost, "status", channels.ReceiveKindStatus, statusHandler)
	return h
}

var statusMapping = map[string]models.MsgStatus{
	"0": models.MsgStatusWired,
	"1": models.MsgStatusWired,
	"2": models.MsgStatusSent,
	"3": models.MsgStatusDelivered,
	"4": models.MsgStatusFailed,
	"6": models.MsgStatusFailed,
}

// receiveMessage handles both MO messages and Stop commands
func (h *handler) receiveMessage(ctx context.Context, c *models.Channel, r *http.Request, in *channels.Received, clog *models.ChannelLog) error {
	err := r.ParseForm()
	if err != nil {
		return err
	}

	text := r.Form.Get("Content")
	from := r.Form.Get("Msisdn")
	keyword := r.Form.Get("Keyword")
	msgID := r.Form.Get("MsgId")

	if from == "" {
		return fmt.Errorf("missing required field 'Msisdn'")
	}

	// if we have a long message id, then this is part of a multipart message, we don't create the message until
	// we have received all parts, which we buffer in Redis
	longID := r.Form.Get("msglong.id")
	if longID != "" {
		longCount, _ := strconv.Atoi(r.Form.Get("msglong.msgcount"))
		longRef, _ := strconv.Atoi(r.Form.Get("msglong.msgref"))

		if longCount == 0 || longRef == 0 {
			return fmt.Errorf("invalid or missing 'msglong.msgcount' or 'msglong.msgref' parameters")
		}

		if longRef < 1 || longRef > longCount {
			return fmt.Errorf("'msglong.msgref' needs to be between 1 and 'msglong.msgcount' inclusive")
		}

		rc := h.Runtime().VK.Get()
		defer rc.Close()

		// first things first, populate the new part we just received
		mapKey := fmt.Sprintf("%s:%s", c.UUID(), longID)
		rc.Send("MULTI")
		rc.Send("HSET", mapKey, longRef, text)
		rc.Send("EXPIRE", mapKey, 300)
		_, err := rc.Do("EXEC")
		if err != nil {
			return err
		}

		// see if we have all the parts we need
		count, err := redis.Int(rc.Do("HLEN", mapKey))
		if err != nil {
			return err
		}

		// we don't have all the parts yet, say we received the message
		if count != longCount {
			return channels.Ignore("Message part received")
		}

		// we have all our parts, grab them and put them together
		// build up the list of keys we are looking up
		keys := make([]any, longCount+1)
		keys[0] = mapKey
		for i := 1; i < longCount+1; i++ {
			keys[i] = fmt.Sprintf("%d", i)
		}

		segments, err := redis.Strings(rc.Do("HMGET", keys...))
		if err != nil {
			return err
		}

		// join our segments in our text
		text = strings.Join(segments, "")

		// finally delete our key, we are done with this message
		rc.Do("DEL", mapKey)
	}

	// create our URN
	urn, err := urns.ParsePhone(from, c.Country(), true, false)
	if err != nil {
		return err
	}

	// if this a stop command, shortcut stopping that contact
	if keyword == "Stop" {
		in.As(channels.ReceiveKindEvent)

		stop := models.NewChannelEvent(c, models.EventTypeStopContact, urn, clog)
		in.Event(stop)
		return nil
	}

	msg := models.NewIncomingMsg(c, urn, text, msgID, clog).WithReceivedOn(dates.Now().UTC())
	in.Msg(msg)
	return nil
}

func (h *handler) Send(ctx context.Context, msg *models.MsgOut, res *channels.SendResult, clog *models.ChannelLog) error {
	username := msg.Channel().StringConfigForKey(models.ConfigUsername, "")
	password := msg.Channel().StringConfigForKey(models.ConfigPassword, "")
	if username == "" || password == "" {
		return channels.ErrChannelConfig
	}

	for _, part := range handlers.SplitMsgByChannel(msg.Channel(), handlers.GetTextAndAttachments(msg), maxMsgLength) {
		// build our request
		params := url.Values{
			"username":     []string{username},
			"password":     []string{password},
			"msisdn":       []string{msg.URN().Path()},
			"msg":          []string{part},
			"serviceid":    []string{msg.Channel().Address()},
			"allowunicode": []string{"true"},
		}

		req, err := http.NewRequest(http.MethodPost, sendURL, strings.NewReader(params.Encode()))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, respBody, err := h.RequestHTTP(req, clog)

		// prefer what MTarget says it sent, since it chooses the encoding
		cost := gsm7.Segments(part)
		smsCount, _, _, _ := jsonparser.Get(respBody, "results", "[0]", "smscount")
		if n, err := strconv.Atoi(string(smsCount)); err == nil && n > 0 {
			cost = n
		}
		res.AddCost(cost)

		if err := handlers.ErrorFromResponse(resp, err); err != nil {
			return err
		}

		// parse our response for our status code and ticket (external id)
		// {
		//	"results": [{
		//		"msisdn": "+447xxxxxxxx",
		//		"smscount": "1",
		//		"code": "0",
		//		"reason": "ACCEPTED",
		//		"ticket": "760eeaa0-5034-11e7-bb92-00000a0a643a"
		//  }]
		// }
		// code and smscount can come back as either strings or numbers
		code, _, _, _ := jsonparser.Get(respBody, "results", "[0]", "code")
		externalID, _ := jsonparser.GetString(respBody, "results", "[0]", "ticket")
		if string(code) == "0" && externalID != "" {
			res.AddExternalID(externalID)
		} else if len(code) == 0 {
			return channels.ErrResponseUnexpected
		} else {
			reason, _ := jsonparser.GetString(respBody, "results", "[0]", "reason")
			return channels.ErrFailedWithReason(string(code), reason)
		}
	}

	return nil
}
