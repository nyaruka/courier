package models

import (
	"context"
	"fmt"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/nyaruka/gocommon/jsonx"
	"github.com/nyaruka/gocommon/queues"
	"github.com/nyaruka/gocommon/urns"
)

// courier only pushes onto mailroom's queue, so the active limit and lease, which only affect popping, don't matter here
var mrQueue = queues.NewFairV3("tasks:realtime", 100, 5*time.Minute)

// mailroom's per-contact queues, nudged via its realtime queue. The nudge TTL should match mailroom's contactNudgeTTL, as
// it's how long a contact's tasks can wait if mailroom loses its nudge before draining its queue.
var mrContactQueues = queues.NewContactsV1("c", mrQueue, 5*time.Minute)

func queueMsgHandling(ctx context.Context, rc redis.Conn, c *Contact, m *MsgIn) error {
	channel := m.Channel()

	body := map[string]any{
		"channel_id":      channel.ID_,
		"msg_uuid":        m.UUID(),
		"msg_external_id": m.ExternalID(),
		"urn":             m.URN().String(),
		"urn_id":          c.URNID_,
		"text":            m.Text(),
		"attachments":     m.Attachments(),
		"contact_created": c.IsNew_,
	}
	if len(c.URNsToAppend_) > 0 {
		body["new_urn"] = newURNTask(c.URNsToAppend_[0]) // mailroom takes one, any others will be reported again
	}
	if len(m.Payload_) > 0 {
		body["payload"] = m.Payload_
	}

	return queueMailroomTask(ctx, rc, "msg_received", channel.OrgID_, c.ID_, body)
}

// the payload for a URN that mailroom should append to a contact
func newURNTask(urn urns.URN) map[string]string {
	return map[string]string{"value": urn.String(), "action": "append"}
}

// queueContactNewURNs queues a contact_changed task for each of the given URNs to append it to the contact
func queueContactNewURNs(ctx context.Context, rc redis.Conn, orgID OrgID, contactID ContactID, channelID ChannelID, urnz []urns.URN) error {
	for _, u := range urnz {
		body := map[string]any{"channel_id": channelID, "new_urn": newURNTask(u)}
		if err := queueMailroomTask(ctx, rc, "contact_changed", orgID, contactID, body); err != nil {
			return err
		}
	}
	return nil
}

func queueEventHandling(ctx context.Context, rc redis.Conn, c *Contact, e *ChannelEvent) error {
	channel := e.Channel()

	body := map[string]any{
		"event_uuid":      e.UUID(),
		"event_type":      e.EventType_,
		"urn_id":          c.URNID_,
		"channel_id":      channel.ID_,
		"extra":           e.Extra(),
		"contact_created": c.IsNew_,
		"occurred_on":     e.OccurredOn_,
	}

	return queueMailroomTask(ctx, rc, "event_received", channel.OrgID_, c.ID_, body)
}

func queueContactCreated(ctx context.Context, rc redis.Conn, ch *Channel, c *Contact) error {
	return queueMailroomTask(ctx, rc, "contact_created", ch.OrgID_, c.ID_, map[string]any{"channel_id": ch.ID_})
}

func queueMsgDeleted(ctx context.Context, rc redis.Conn, ch *Channel, msgUUID MsgUUID, contactID ContactID) error {
	return queueMailroomTask(ctx, rc, "msg_deleted", ch.OrgID_, contactID, map[string]any{"msg_uuid": msgUUID})
}

// queueMailroomTask queues the passed in task to mailroom. Mailroom processes both messages and
// channel event tasks through the same ordered queue.
func queueMailroomTask(ctx context.Context, rc redis.Conn, taskType string, orgID OrgID, contactID ContactID, body map[string]any) (err error) {
	eventJSON := jsonx.MustMarshal(mrTask{
		Type:     taskType,
		Task:     body,
		QueuedOn: time.Now(),
	})

	// the task which nudges mailroom to drain the contact's queue, if it isn't already
	nudgeJSON := jsonx.MustMarshal(mrTask{
		Type:     "process_contact_queue",
		Task:     mrContactTask{ContactID: contactID},
		QueuedOn: time.Now(),
	})

	if _, err := mrContactQueues.Push(ctx, rc, queues.OwnerID(fmt.Sprint(orgID)), fmt.Sprint(contactID), eventJSON, false, nudgeJSON, true); err != nil {
		return fmt.Errorf("error pushing task onto contact queue: %w", err)
	}

	return nil
}

type mrContactTask struct {
	ContactID ContactID `json:"contact_id"`
}

type mrTask struct {
	Type     string    `json:"type"`
	Task     any       `json:"task"`
	QueuedOn time.Time `json:"queued_on"`
}
