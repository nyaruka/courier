package models

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/gocommon/aws/dynamo"
	"github.com/nyaruka/gocommon/dbutil"
	"github.com/nyaruka/gocommon/svclogs"
	"github.com/nyaruka/gocommon/syncx"
	"github.com/nyaruka/gocommon/urns"
	"github.com/nyaruka/gocommon/uuids"
	"github.com/nyaruka/goflow/core/events"
	"github.com/nyaruka/null/v3"
	"github.com/vinovest/sqlx"
)

// StatusUpdate represents a status update on a message
type StatusUpdate struct {
	ChannelUUID_        ChannelUUID  `json:"channel_uuid"                    db:"channel_uuid"`
	ChannelID_          ChannelID    `json:"channel_id"                      db:"channel_id"`
	MsgUUID_            MsgUUID      `json:"msg_uuid,omitempty"              db:"msg_uuid"`
	ExternalIdentifier_ string       `json:"external_identifier,omitempty"   db:"external_identifier"`
	Status_             MsgStatus    `json:"status"                          db:"status"`
	LogUUID             svclogs.UUID `json:"log_uuid"                        db:"log_uuid"`

	// URNs the provider reported for the message's recipient alongside the status, to be added to the contact if
	// they don't already have them - e.g. a WhatsApp business-scoped user ID on a delivery report
	OtherURNs_ []urns.URN `json:"other_urns,omitempty" db:"-"`

	// every distinct external ID the provider gave the parts of the message when it was sent - only set on the sender's
	// own update, when the provider reports on them, and recorded as a segment each
	SentExternalIDs_ []string `json:"sent_external_ids,omitempty" db:"-"`
}

func (s *StatusUpdate) EventUUID() uuids.UUID    { return uuids.UUID(s.MsgUUID_) }
func (s *StatusUpdate) ChannelUUID() ChannelUUID { return s.ChannelUUID_ }
func (s *StatusUpdate) MsgUUID() MsgUUID         { return s.MsgUUID_ }

func (s *StatusUpdate) ExternalIdentifier() string { return s.ExternalIdentifier_ }

func (s *StatusUpdate) Status() MsgStatus          { return s.Status_ }
func (s *StatusUpdate) SetStatus(status MsgStatus) { s.Status_ = status }

func (s *StatusUpdate) OtherURNs() []urns.URN { return s.OtherURNs_ }

func (s *StatusUpdate) SentExternalIDs() []string { return s.SentExternalIDs_ }

// SetSentExternalIDs records the external IDs a send returned, which become the message's segments. Multi-part sends
// can return the same ID for several parts, so they're deduped.
func (s *StatusUpdate) SetSentExternalIDs(ids []string) {
	s.SentExternalIDs_ = nil
	for _, id := range ids {
		if id != "" && !slices.Contains(s.SentExternalIDs_, id) {
			s.SentExternalIDs_ = append(s.SentExternalIDs_, id)
		}
	}
}

// whether this is a provider's report on one part of a message, identified by that part's external ID, which is recorded
// on the part's segment, the message's status being derived from those of all its segments (see writeSegmentReports).
// Only the sender's own updates have no external ID. Errored reports bypass segments so that they keep their message
// level retry semantics.
func (s *StatusUpdate) isSegmentReport() bool {
	_, isSegmentStatus := segmentsStatusRank[s.Status_]
	return s.ExternalIdentifier_ != "" && isSegmentStatus
}

// WithPartID identifies the part of the message that a report keyed by msg UUID is about, by the external ID the
// provider gave it, so that the report is recorded on that part's segment like a report keyed by external ID. The ID
// must be exactly what the sender recorded for that part, as any other value becomes a segment of its own which holds
// the msg's status back. An empty ID leaves the report on the whole message.
func (s *StatusUpdate) WithPartID(externalID string) *StatusUpdate {
	if externalID != "" {
		s.ExternalIdentifier_ = externalID
	}
	return s
}

// WithOtherURN adds a URN the provider reported for the recipient, to be added to their contact when this status
// is written
func (s *StatusUpdate) WithOtherURN(urn urns.URN) *StatusUpdate {
	s.OtherURNs_ = append(s.OtherURNs_, urn)
	return s
}

// NewStatusUpdate creates a provider's report on the message with the given UUID. It's recorded on a single segment for
// the whole message, keyed by its UUID, which is only its sole segment if the send returned no external IDs - a
// provider which reports on the parts it returned IDs for must say which part with WithPartID.
func NewStatusUpdate(channel *Channel, uuid MsgUUID, status MsgStatus, clog *ChannelLog) *StatusUpdate {
	s := NewSendStatusUpdate(channel, uuid, status, clog)
	s.ExternalIdentifier_ = string(uuid)
	return s
}

// NewSendStatusUpdate creates the sender's own update on the message with the given UUID, which is written to the
// message itself
func NewSendStatusUpdate(channel *Channel, uuid MsgUUID, status MsgStatus, clog *ChannelLog) *StatusUpdate {
	return &StatusUpdate{
		ChannelUUID_: channel.UUID(),
		ChannelID_:   channel.ID(),
		MsgUUID_:     uuid,
		Status_:      status,
		LogUUID:      clog.UUID,
	}
}

// NewStatusUpdateByExternalID creates a new status update for the given external id
func NewStatusUpdateByExternalID(channel *Channel, externalID string, status MsgStatus, clog *ChannelLog) *StatusUpdate {
	s := NewSendStatusUpdate(channel, "", status, clog)
	s.ExternalIdentifier_ = externalID
	return s
}

// WriteStatusUpdate queues the passed in status update to be written to the database by the batched status writer
func WriteStatusUpdate(ctx context.Context, rt *runtime.Runtime, status *StatusUpdate) error {
	log := slog.With("msg_uuid", status.MsgUUID(), "msg_external_id", status.ExternalIdentifier(), "status", status.Status())

	if status.MsgUUID() == "" && status.ExternalIdentifier() == "" {
		return errors.New("message status with no UUID or external id")
	}

	if status.MsgUUID() != "" {
		// this is a message we've just sent and were given external ids for, so that reports which arrive before its
		// segments are written can still find it
		if len(status.SentExternalIDs_) > 0 {
			rc := rt.VK.Get()
			defer rc.Close()

			for _, extID := range status.SentExternalIDs_ {
				err := sentExternalIDs.Set(ctx, rc, sentExternalIDKey(status.ChannelID_, extID), string(status.MsgUUID()))
				if err != nil {
					log.Error("error recording external id", "error", err)
				}
			}
		}

		// we sent a message that errored so clear our sent flag to allow it to be retried
		if status.Status() == MsgStatusErrored {
			err := ClearMsgSent(ctx, rt, status.MsgUUID())
			if err != nil {
				log.Error("error clearing sent flags", "error", err)
			}
		}
	}

	// queue the status to written by the batch writer
	statusWriter.Queue(status)
	log.Debug("status update queued")

	return nil
}

// StatusWriter handles batched writes of status updates to the database
type StatusWriter struct {
	*syncx.Batcher[*StatusUpdate]
}

// NewStatusWriter creates a new status update writer
func NewStatusWriter(rt *runtime.Runtime) *StatusWriter {
	return &StatusWriter{
		Batcher: syncx.NewBatcher(func(batch []*StatusUpdate) {
			// keep this comfortably under the shutdown watchdog since final flushes happen during shutdown -
			// statuses that can't be written in time will be spooled instead
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			writeStatusUpdates(ctx, rt, batch)

		}, 1000, time.Millisecond*500, 1000),
	}
}

// flushStatuses is the flush function for the status spool - it retries writing spooled status updates to the
// database, returning those that fail again so they're respooled
func flushStatuses(ctx context.Context, rt *runtime.Runtime, batch []*StatusUpdate) ([]*StatusUpdate, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second*30)
	defer cancel()

	unresolved, unwritten, err := writeStatusUpdatesToDB(ctx, rt, batch)
	if err != nil {
		// respool only what wasn't committed, as reapplying an update can count an errored attempt twice
		slog.Error("error writing spooled statuses", "error", err)
		return unwritten, nil
	}
	logUnresolved(slog.Default(), unresolved)
	return nil, nil
}

// tries to write a batch of message statuses to the database and spools those that fail
func writeStatusUpdates(ctx context.Context, rt *runtime.Runtime, batch []*StatusUpdate) {
	log := slog.With("comp", "status writer")

	unresolved, unwritten, err := writeStatusUpdatesToDB(ctx, rt, batch)

	// if we received an error, try what wasn't committed again one at a time (in case it is one value hanging us up)
	if err != nil {
		var toSpool []*StatusUpdate

		for _, s := range unwritten {
			_, _, err = writeStatusUpdatesToDB(ctx, rt, []*StatusUpdate{s})
			if err != nil {
				log := log.With("msg_uuid", s.MsgUUID())

				if qerr := dbutil.AsQueryError(err); qerr != nil {
					query, params := qerr.Query()
					log = log.With("sql", query, "sql_params", params)
				}

				log.Error("error writing msg status", "error", err)

				toSpool = append(toSpool, s)
			}
		}

		if len(toSpool) > 0 {
			if err := statusSpool.Add(toSpool); err != nil {
				log.Error("error writing statuses to spool", "error", err) // just have to log and move on
			}
		}
	} else {
		logUnresolved(log, unresolved)
	}
}

func logUnresolved(log *slog.Logger, unresolved []*StatusUpdate) {
	for _, s := range unresolved {
		log.Warn(fmt.Sprintf("unable to find message with channel_id=%d and external_identifier=%s", s.ChannelID_, s.ExternalIdentifier_))
	}
}

// writes a batch of msg status updates to the database - messages that can't be resolved are returned and aren't
// considered an error. On error, also returns the updates which weren't committed.
func writeStatusUpdatesToDB(ctx context.Context, rt *runtime.Runtime, statuses []*StatusUpdate) ([]*StatusUpdate, []*StatusUpdate, error) {
	// get the statuses which are missing msg UUIDs
	missingUUID := make([]*StatusUpdate, 0, len(statuses))
	for _, s := range statuses {
		if s.MsgUUID_ == "" {
			missingUUID = append(missingUUID, s)
		}
	}

	if len(missingUUID) > 0 {
		if err := resolveStatusUpdateByExternalIdentifier(ctx, rt, missingUUID); err != nil {
			return nil, statuses, fmt.Errorf("error resolving status updates by external identifier: %w", err)
		}
	}

	resolved := make([]*StatusUpdate, 0, len(statuses))
	unresolved := make([]*StatusUpdate, 0, len(statuses))

	for _, s := range statuses {
		if s.MsgUUID_ != "" {
			resolved = append(resolved, s)
		} else {
			unresolved = append(unresolved, s)
		}
	}

	var unwritten []*StatusUpdate
	var writeErr error

	if len(resolved) > 0 {
		var changes []*StatusChange
		changes, unwritten, writeErr = writeStatusUpdateRounds(ctx, rt, resolved)
		if writeErr != nil {
			writeErr = fmt.Errorf("error writing resolved status updates: %w", writeErr)
		}

		// an errored report resolved by external id couldn't clear the sent flag when it was queued, and without that
		// the retry would be skipped as a duplicate send
		clearSentOfErrored(ctx, rt, changes)

		for _, c := range changes {
			if _, err := rt.Dynamo.History.Queue(c); err != nil {
				slog.Error("error queuing status change to writer", "error", err, "msg_uuid", c.MsgUUID, "msg_status", c.MsgStatus)
			}
		}

		// tallying failures, and publishing changes to any subscribed history sockets, are best-effort with their own
		// short timeout so a Centrifugo or Valkey stall can't eat into the batch's DB write budget
		pubCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		incrementFailedTallies(pubCtx, rt, changes)

		if err := PublishStatusChanges(pubCtx, rt, changes); err != nil {
			slog.Error("error publishing status changes", "error", err)
		}
	}

	if writeErr != nil {
		// unresolved updates aren't retried, so log them as when the write succeeds
		logUnresolved(slog.Default(), unresolved)
		return nil, unwritten, writeErr
	}
	return unresolved, nil, nil
}

func clearSentOfErrored(ctx context.Context, rt *runtime.Runtime, changes []*StatusChange) {
	for _, c := range changes {
		if c.MsgStatus == MsgStatusErrored {
			if err := ClearMsgSent(ctx, rt, c.MsgUUID); err != nil {
				slog.Error("error clearing sent flag", "error", err, "msg_uuid", c.MsgUUID)
			}
		}
	}
}

// counts the messages which the given changes failed on their channels, logging rather than failing on errors since
// the statuses have already been written. A message is counted on the day it was created, like the tally of outgoing
// messages it's a fraction of, and only once because failed is terminal.
func incrementFailedTallies(ctx context.Context, rt *runtime.Runtime, changes []*StatusChange) {
	amounts := make(map[string]int64)
	for _, c := range changes {
		if c.MsgStatus == MsgStatusFailed {
			amounts[dailyChannelTally(c.ChannelID, "text:failed", c.MsgCreatedOn)]++
		}
	}
	if len(amounts) == 0 {
		return
	}

	vc := rt.VK.Get()
	defer vc.Close()

	if err := rt.Tallies.Increment(ctx, vc, amounts); err != nil {
		slog.Error("error incrementing failed msg tallies", "error", err)
	}
}

// dailyChannelTally returns the tally field for the given channel's total of scope on the UTC day of t, e.g.
// C123|text:failed@2025-05-04
func dailyChannelTally(channelID ChannelID, scope string, t time.Time) string {
	return fmt.Sprintf("C%d|%s@%s", channelID, scope, t.UTC().Format(time.DateOnly))
}

const sqlResolveStatusBySegment = `
SELECT m.uuid, sg.channel_id, sg.external_identifier
  FROM msgs_msgsegment sg
  JOIN msgs_msg m ON m.id = sg.msg_id
 WHERE (sg.channel_id, sg.external_identifier) IN (VALUES(:channel_id::int, :external_identifier))`

func sentExternalIDKey(channelID ChannelID, extID string) string {
	return fmt.Sprintf("%d|%s", channelID, extID)
}

// tries to resolve msg UUIDs for the given statuses using their external identifiers
func resolveStatusUpdateByExternalIdentifier(ctx context.Context, rt *runtime.Runtime, statuses []*StatusUpdate) error {
	rc := rt.VK.Get()
	defer rc.Close()

	chAndExtKeys := make([]string, len(statuses))
	for i, s := range statuses {
		chAndExtKeys[i] = sentExternalIDKey(s.ChannelID_, s.ExternalIdentifier_)
	}
	cachedUUIDs, err := sentExternalIDs.MGet(ctx, rc, chAndExtKeys...)
	if err != nil {
		// log error but we continue and try to get ids from the database
		slog.Error("error looking up sent message ids in valkey", "error", err)
		cachedUUIDs = make([]string, len(statuses))
	}

	// collect the statuses that couldn't be resolved from cache, update the ones that could
	notInCache := make([]*StatusUpdate, 0, len(statuses))
	for i, val := range cachedUUIDs {
		if val != "" && uuids.Is(val) {
			statuses[i].MsgUUID_ = MsgUUID(val)
		} else {
			notInCache = append(notInCache, statuses[i])
		}
	}

	if len(notInCache) == 0 {
		return nil
	}

	return resolveStatusUpdatesBySegment(ctx, rt, notInCache)
}

// sets msg UUIDs on the given statuses from the segments with their channel and external IDs
func resolveStatusUpdatesBySegment(ctx context.Context, rt *runtime.Runtime, statuses []*StatusUpdate) error {
	// create a mapping of channel id + external id -> statuses
	statusesByExt := make(map[segmentKey][]*StatusUpdate, len(statuses))
	for _, s := range statuses {
		k := segmentKey{s.ChannelID_, s.ExternalIdentifier_}
		statusesByExt[k] = append(statusesByExt[k], s)
	}

	sql, params, err := dbutil.BulkSQL(rt.DB, sqlResolveStatusBySegment, statuses)
	if err != nil {
		return err
	}

	rows, err := rt.DB.QueryContext(ctx, sql, params...)
	if err != nil {
		return err
	}
	defer rows.Close()

	var msgUUID MsgUUID
	var k segmentKey

	for rows.Next() {
		if err := rows.Scan(&msgUUID, &k.channelID, &k.externalID); err != nil {
			return fmt.Errorf("error scanning rows: %w", err)
		}

		// find the statuses with this channel ID and external ID and update their msg UUID
		for _, s := range statusesByExt[k] {
			s.MsgUUID_ = msgUUID
		}
	}
	return rows.Err()
}

// identifies a segment, i.e. a part of an outgoing message
type segmentKey struct {
	channelID  ChannelID
	externalID string
}

// the expression which computes the new status of a message from its current status and the one being written. It's
// referenced several times in the update statement below - to write the status itself and to derive the folder and
// sent_on that go with it - and lives here as a single constant so they can't drift apart.
//
// Status updates arrive out of order - a provider's callback can overtake the sender's own wired write, and sent and
// delivered callbacks often land within the same batch window - so a message's status only ever moves forward:
//
//   - failed and read are terminal
//   - delivered only moves on to read, or to failed for providers that report that way
//   - sent doesn't go back to wired
//   - an errored send attempt is recorded against anything short of delivery, and flips the message to failed once
//     the attempt limit is reached
//
// An update that would move a message backwards leaves the status as it is, but is still recorded on the message's
// log so it can be seen in the channel log history - up to a limit, see maxMsgLogUUIDs.
const sqlNewMsgStatus = `CASE 
		WHEN msgs_msg.status IN ('F', 'R') THEN msgs_msg.status
		WHEN msgs_msg.status = 'D' AND s.status NOT IN ('R', 'F') THEN 'D'
		WHEN msgs_msg.status = 'S' AND s.status = 'W' THEN 'S'
		WHEN s.status = 'E' THEN CASE WHEN msgs_msg.error_count >= 2 THEN 'F' ELSE 'E' END
		ELSE s.status 
		END`

// whether the update being written is an errored send attempt that the message will record, i.e. one that advances
// its error count and schedules a retry - an errored attempt reported against an already delivered, read or failed
// message doesn't.
const sqlIsErrorAttempt = `(s.status = 'E' AND msgs_msg.status NOT IN ('D', 'R', 'F'))`

// the number of channel logs after which a message ignores status updates that wouldn't change it. Real messages get
// nowhere near it, so past it they're replays, which would otherwise grow the message's logs and rewrite its row
// without limit. Updates that do change it are always written so a message can't be left stuck mid-send, and there
// can only be a few more of those because a message's status only moves forward and its errored attempts are limited.
const maxMsgLogUUIDs = 25

// the craziness below lets us update our status to 'F' and schedule retries without knowing anything about the message.
// the folder derivation assumes the message is visible, which holds because nothing makes an outgoing message
// non-visible - if that ever changes, a deleted message needs its own folder rather than one derived from status.
// the self join on msgs_msg exists only to return the status the message had before the update, so that updates
// that turned out not to change it aren't reported as changes.
//
// next_attempt is only ever set whilst a message is awaiting a retry - errored here, or initializing when mailroom
// requeues it - and cleared as soon as it moves on. It's what the index on messages awaiting a retry is on, so a
// message that's been sent or failed can't be left in it. That also means that once a message is wired, the updates
// that follow (sent, delivered, read, and updates that only add to the log) only touch columns that no index
// references, so postgres can apply them as heap-only tuple updates without touching any index at all. Keep it that
// way: an assignment that writes an unchanged value doesn't count, but one that changes an indexed column - folder,
// next_attempt - after a message is wired would cost every status update on the table.
//
// An outgoing message's external IDs live on its segments, so its external_identifier is never written here.
//
// An update with no log UUID is a report already logged on its segment, so it's only written if it changes the message.
//
// A message which this wires and which already has segments past wired was overtaken by reports on them, which couldn't
// change it before it was wired - see writeOvertakenStatus.
var sqlUpdateMsgByUUID = fmt.Sprintf(`
UPDATE msgs_msg SET 
	status = %[1]s,
	folder = CASE (%[1]s)::varchar(1) 
		WHEN 'W' THEN 'S' WHEN 'S' THEN 'S' WHEN 'D' THEN 'S' WHEN 'R' THEN 'S' 
		WHEN 'F' THEN 'X' 
		ELSE 'O' -- initializing, queued or errored 
		END,
	error_count = CASE WHEN %[2]s THEN msgs_msg.error_count + 1 ELSE msgs_msg.error_count END,
	next_attempt = CASE WHEN (%[1]s) = 'E' THEN NOW() + (5 * (msgs_msg.error_count+1) * interval '1 minutes') ELSE NULL END,
	failed_reason = CASE WHEN %[2]s AND msgs_msg.error_count >= 2 THEN 'E' ELSE msgs_msg.failed_reason END,
	sent_on = CASE WHEN (%[1]s) IN ('W', 'S', 'D', 'R') THEN COALESCE(msgs_msg.sent_on, NOW()) ELSE NULL END,
	modified_on = NOW(),
	log_uuids = CASE WHEN s.log_uuid IS NULL THEN msgs_msg.log_uuids ELSE array_append(msgs_msg.log_uuids, s.log_uuid) END
    FROM 
        (VALUES(:msg_uuid::uuid, :channel_id::int, :status, NULLIF(:log_uuid, '')::uuid)) AS s(msg_uuid, channel_id, status, log_uuid),
        contacts_contact c,
        msgs_msg old
    WHERE msgs_msg.uuid = s.msg_uuid AND msgs_msg.channel_id = s.channel_id AND msgs_msg.direction = 'O' AND c.id = msgs_msg.contact_id AND old.id = msgs_msg.id
      AND ((s.log_uuid IS NOT NULL AND COALESCE(cardinality(msgs_msg.log_uuids), 0) < %[3]d) OR (%[1]s) != msgs_msg.status OR %[2]s)
RETURNING msgs_msg.uuid AS msg_uuid, msgs_msg.status AS msg_status, msgs_msg.failed_reason, c.id AS contact_id, c.uuid AS contact_uuid, msgs_msg.org_id, msgs_msg.channel_id, msgs_msg.created_on AS msg_created_on, msgs_msg.status IS DISTINCT FROM old.status AS changed,
       CASE WHEN msgs_msg.status = 'W' AND old.status != 'W' THEN EXISTS (SELECT 1 FROM msgs_msgsegment sg WHERE sg.msg_id = msgs_msg.id AND sg.status != 'W') ELSE FALSE END AS overtaken`, sqlNewMsgStatus, sqlIsErrorAttempt, maxMsgLogUUIDs)

// inserts a wired segment for each part of a message the sender sent - a part which a provider report got to first
// keeps the status it reported - and deletes the message's segments from earlier send attempts, which would otherwise
// hold back or fail a message that has since been sent in full
const sqlInsertSentSegments = `
WITH s(msg_uuid, channel_id, external_identifier) AS (
    VALUES(:msg_uuid::uuid, :channel_id::int, :external_identifier)
), sm AS (
    SELECT s.channel_id, s.external_identifier, m.id AS msg_id
      FROM s JOIN msgs_msg m ON m.uuid = s.msg_uuid AND m.channel_id = s.channel_id AND m.direction = 'O'
), stale AS (
    DELETE FROM msgs_msgsegment d
     WHERE d.msg_id IN (SELECT msg_id FROM sm) AND (d.channel_id, d.external_identifier) NOT IN (SELECT channel_id, external_identifier FROM sm)
)
INSERT INTO msgs_msgsegment(channel_id, external_identifier, msg_id, status)
     SELECT channel_id, external_identifier, msg_id, 'W' FROM sm
ON CONFLICT DO NOTHING`

// the status of a segment moves forward like a message's (see sqlNewMsgStatus), but without errored attempts
const sqlNewSegmentStatus = `CASE
		WHEN sg.status IN ('F', 'R') THEN sg.status
		WHEN sg.status = 'D' AND EXCLUDED.status NOT IN ('R', 'F') THEN 'D'
		WHEN sg.status = 'S' AND EXCLUDED.status = 'W' THEN 'S'
		ELSE EXCLUDED.status
		END`

// takes a transaction scoped lock on each of a set of messages, so that writes to the same message and its segments,
// made concurrently, can't each derive its status without seeing the others. They're taken in id order so that
// concurrent rounds can't take them in opposite orders and deadlock. They're advisory locks rather than row locks
// because a row lock writes to the message's row, and reports which don't change the message shouldn't touch it.
const sqlLockMsgs = `
SELECT pg_advisory_xact_lock(id) FROM (
    SELECT m.id FROM msgs_msg m
     WHERE m.uuid IN (SELECT s.msg_uuid FROM (VALUES(:msg_uuid::uuid)) AS s(msg_uuid))
     ORDER BY m.id OFFSET 0
) ids`

// the status of a message derived from the given statuses of its segments: failed if any part failed, otherwise that
// of its least advanced part
func sqlSegmentsStatus(col string) string {
	return fmt.Sprintf(`CASE WHEN bool_or(%[1]s = 'F') THEN 'F' ELSE COALESCE((ARRAY['W', 'S', 'D', 'R'])[min(array_position(ARRAY['W', 'S', 'D', 'R']::varchar[], %[1]s))], 'W') END`, col)
}

// writes provider reports to their segments, creating any the sender hasn't yet, and returns for each written report
// its message, with the status derived from the message's segments before and after it. Like messages, a segment past
// the log cap only takes reports that change it, and a report that isn't written isn't returned. Reading the table
// within the statement sees it as it was before the insert, which is the before, so the segments being written are
// taken from what the insert returns for the after - and as it was once the messages were locked, so it includes every
// other part written before.
var sqlWriteSegmentReports = fmt.Sprintf(`
WITH s(msg_uuid, channel_id, external_identifier, status, log_uuid) AS (
    VALUES(:msg_uuid::uuid, :channel_id::int, :external_identifier, :status, :log_uuid::uuid)
), written AS (
    INSERT INTO msgs_msgsegment AS sg (channel_id, external_identifier, msg_id, status, log_uuids)
         SELECT s.channel_id, s.external_identifier, m.id, s.status, ARRAY[s.log_uuid]
           FROM s JOIN msgs_msg m ON m.uuid = s.msg_uuid AND m.channel_id = s.channel_id AND m.direction = 'O'
    ON CONFLICT (channel_id, external_identifier) DO UPDATE SET
        status = %[1]s,
        log_uuids = array_append(sg.log_uuids, EXCLUDED.log_uuids[1])
      WHERE COALESCE(cardinality(sg.log_uuids), 0) < %[2]d OR (%[1]s) != sg.status
    RETURNING sg.channel_id, sg.external_identifier, sg.msg_id, sg.status
), before AS (
    SELECT o.msg_id, %[3]s AS status FROM msgs_msgsegment o WHERE o.msg_id IN (SELECT msg_id FROM written) GROUP BY o.msg_id
), after AS (
    SELECT a.msg_id, %[4]s AS status FROM (
        SELECT msg_id, status FROM written
         UNION ALL
        SELECT o.msg_id, o.status FROM msgs_msgsegment o
         WHERE o.msg_id IN (SELECT msg_id FROM written) AND (o.channel_id, o.external_identifier) NOT IN (SELECT channel_id, external_identifier FROM written)
    ) a GROUP BY a.msg_id
)
SELECT w.channel_id, w.external_identifier, m.status AS stored_status, COALESCE(b.status, 'W') AS status_before, a.status AS status_after, 
       m.uuid AS msg_uuid, m.failed_reason, c.id AS contact_id, c.uuid AS contact_uuid, m.org_id, m.created_on AS msg_created_on
  FROM written w
  JOIN after a ON a.msg_id = w.msg_id
  LEFT JOIN before b ON b.msg_id = w.msg_id
  JOIN msgs_msg m ON m.id = w.msg_id
  JOIN contacts_contact c ON c.id = m.contact_id`, sqlNewSegmentStatus, maxMsgLogUUIDs, sqlSegmentsStatus("o.status"), sqlSegmentsStatus("a.status"))

// the status of each of the given messages derived from its segments
var sqlSelectSegmentsStatus = fmt.Sprintf(`
SELECT m.uuid AS msg_uuid, %[1]s AS status_after, m.failed_reason, c.id AS contact_id, c.uuid AS contact_uuid, m.org_id, m.channel_id, m.created_on AS msg_created_on
  FROM msgs_msg m
  JOIN msgs_msgsegment sg ON sg.msg_id = m.id
  JOIN contacts_contact c ON c.id = m.contact_id
 WHERE m.uuid IN (SELECT s.msg_uuid FROM (VALUES(:msg_uuid::uuid)) AS s(msg_uuid))
 GROUP BY m.id, c.id`, sqlSegmentsStatus("sg.status"))

// a message whose status, derived from its segments, a write to them has changed - or may have
type segmentsStatus struct {
	ChannelID    ChannelID   `db:"channel_id"`
	ExternalID   string      `db:"external_identifier"`
	StoredStatus MsgStatus   `db:"stored_status"`
	StatusBefore MsgStatus   `db:"status_before"`
	StatusAfter  MsgStatus   `db:"status_after"`
	MsgUUID      MsgUUID     `db:"msg_uuid"`
	FailedReason null.String `db:"failed_reason"`
	ContactID    ContactID   `db:"contact_id"`
	ContactUUID  ContactUUID `db:"contact_uuid"`
	OrgID        OrgID       `db:"org_id"`
	MsgCreatedOn time.Time   `db:"msg_created_on"`
}

func (s *segmentsStatus) change() *StatusChange {
	return &StatusChange{
		ContactUUID:  s.ContactUUID,
		MsgUUID:      s.MsgUUID,
		MsgStatus:    s.StatusAfter,
		FailedReason: s.FailedReason,
		OrgID:        s.OrgID,
		ChannelID:    s.ChannelID,
		MsgCreatedOn: s.MsgCreatedOn,
		CreatedOn:    time.Now(),
	}
}

// the order in which the parts of a message advance
var segmentsStatusRank = map[MsgStatus]int{
	MsgStatusWired: 0, MsgStatusSent: 1, MsgStatusDelivered: 2, MsgStatusRead: 3, MsgStatusFailed: 4,
}

// a part of a message the sender sent, to be recorded as a segment
type sentSegment struct {
	MsgUUID    MsgUUID   `db:"msg_uuid"`
	ChannelID  ChannelID `db:"channel_id"`
	ExternalID string    `db:"external_identifier"`
}

// records the segments of the messages the sender sent in a batch. They're written ahead of the batch's rounds so that
// reports in the same batch see every part of their message.
func writeSentSegments(ctx context.Context, rt *runtime.Runtime, statuses []*StatusUpdate) error {
	sent := make([]*sentSegment, 0)
	for _, s := range statuses {
		if s.Status_ == MsgStatusWired {
			for _, extID := range s.SentExternalIDs_ {
				sent = append(sent, &sentSegment{MsgUUID: s.MsgUUID_, ChannelID: s.ChannelID_, ExternalID: extID})
			}
		}
	}
	if len(sent) == 0 {
		return nil
	}
	if err := dbutil.BulkQuery(ctx, rt.DB, sqlInsertSentSegments, sent); err != nil {
		return fmt.Errorf("error inserting sent segments: %w", err)
	}
	return nil
}

// locks the given messages until the end of the transaction, see sqlLockMsgs
func lockMsgs(ctx context.Context, rt *runtime.Runtime, tx *sqlx.Tx, statuses []*StatusUpdate) error {
	query, args, err := dbutil.BulkSQL(rt.DB, sqlLockMsgs, statuses)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("error locking messages: %w", err)
	}
	return nil
}

// writes the segment reports in a set of status updates, containing at most one per message. Must be called in a
// transaction which has locked their messages. Returns the updates still to be written to messages, and the changes in
// status and URNs reported by the segment reports.
//
// A wired message's status is derived from its segments by readers, so a report on one of them only changes the
// message itself when it fails it, which is kept on the message as it's what puts it in the failed folder. Its other
// changes are only returned to be recorded in its history. An errored message is still failed by a failed part, rather
// than retried, as is one whose own status is past wired because it was sent before statuses were derived from
// segments - their other reports only change their segments. And a message that isn't wired yet because its sender's
// write hasn't landed isn't changed at all, as that write picks up the status (see writeOvertakenStatus).
func writeSegmentReports(
	ctx context.Context, rt *runtime.Runtime, tx *sqlx.Tx, statuses []*StatusUpdate,
) ([]*StatusUpdate, []*StatusChange, []*contactNewURNs, error) {
	reports := make([]*StatusUpdate, 0)
	for _, s := range statuses {
		if s.isSegmentReport() {
			reports = append(reports, s)
		}
	}
	if len(reports) == 0 {
		return statuses, nil, nil, nil
	}

	query, args, err := dbutil.BulkSQL(rt.DB, sqlWriteSegmentReports, reports)
	if err != nil {
		return nil, nil, nil, err
	}
	rows, err := tx.QueryxContext(ctx, query, args...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("error writing segment reports: %w", err)
	}
	defer rows.Close()

	written := make(map[segmentKey]*segmentsStatus, len(reports))
	for rows.Next() {
		r := &segmentsStatus{}
		if err := rows.StructScan(r); err != nil {
			return nil, nil, nil, fmt.Errorf("error scanning segment report: %w", err)
		}
		written[segmentKey{r.ChannelID, r.ExternalID}] = r
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("error reading segment reports: %w", err)
	}

	msgUpdates := make([]*StatusUpdate, 0, len(statuses))
	changes := make([]*StatusChange, 0, len(reports))
	newURNs := make([]*contactNewURNs, 0)

	for _, s := range statuses {
		if !s.isSegmentReport() {
			msgUpdates = append(msgUpdates, s)
			continue
		}
		r := written[segmentKey{s.ChannelID_, s.ExternalIdentifier_}]
		if r == nil {
			continue
		}

		if len(s.OtherURNs_) > 0 {
			contact := &Contact{OrgID_: r.OrgID, ID_: r.ContactID, UUID_: r.ContactUUID}
			newURNs = append(newURNs, &contactNewURNs{Contact: contact, ChannelID: s.ChannelID_, URNs: s.OtherURNs_})
		}

		// a copy, as the original is retried as it is if the batch fails, and its log and URNs are already recorded
		msgUpdate := func() {
			u := *s
			u.Status_ = r.StatusAfter
			u.LogUUID = ""
			u.OtherURNs_ = nil
			msgUpdates = append(msgUpdates, &u)
		}

		switch r.StoredStatus {
		case MsgStatusWired:
			if r.StatusAfter == MsgStatusFailed {
				msgUpdate()
			} else if segmentsStatusRank[r.StatusAfter] > segmentsStatusRank[r.StatusBefore] {
				changes = append(changes, r.change())
			}
		case MsgStatusErrored, MsgStatusSent, MsgStatusDelivered, MsgStatusRead:
			if r.StatusAfter == MsgStatusFailed {
				msgUpdate()
			}
		}
	}
	return msgUpdates, changes, newURNs, nil
}

// picks up the status, derived from their segments, of messages which have just been wired and whose segments reports
// had already moved past wired, when they couldn't change the messages. Returns the changes in status, and writes any
// failures to the messages. Must be called in the transaction which wired them, with them locked.
func writeOvertakenStatus(ctx context.Context, rt *runtime.Runtime, tx *sqlx.Tx, msgUUIDs []MsgUUID) ([]*StatusChange, error) {
	if len(msgUUIDs) == 0 {
		return nil, nil
	}

	msgs := make([]*StatusUpdate, len(msgUUIDs))
	for i, u := range msgUUIDs {
		msgs[i] = &StatusUpdate{MsgUUID_: u}
	}
	query, args, err := dbutil.BulkSQL(rt.DB, sqlSelectSegmentsStatus, msgs)
	if err != nil {
		return nil, err
	}
	derived := make([]*segmentsStatus, 0, len(msgUUIDs))
	if err := sqlx.SelectContext(ctx, tx, &derived, query, args...); err != nil {
		return nil, fmt.Errorf("error selecting status of overtaken messages: %w", err)
	}

	changes := make([]*StatusChange, 0, len(derived))
	failed := make([]*StatusUpdate, 0)
	for _, d := range derived {
		if d.StatusAfter == MsgStatusFailed {
			failed = append(failed, &StatusUpdate{ChannelID_: d.ChannelID, MsgUUID_: d.MsgUUID, Status_: MsgStatusFailed})
		} else if d.StatusAfter != MsgStatusWired {
			changes = append(changes, d.change())
		}
	}

	failedChanges, _, _, err := updateMsgStatuses(ctx, rt, tx, failed)
	if err != nil {
		return nil, err
	}
	return append(changes, failedChanges...), nil
}

// WriteStatusUpdates writes the given status updates to the database and returns the resulting changes in message
// status. Updates which don't change a message's status - because it's already moved past them - aren't returned.
func WriteStatusUpdates(ctx context.Context, rt *runtime.Runtime, statuses []*StatusUpdate) ([]*StatusChange, error) {
	changes, _, err := writeStatusUpdateRounds(ctx, rt, statuses)
	if err != nil {
		return nil, err
	}
	return changes, nil
}

// writeStatusUpdateRounds is WriteStatusUpdates, but on error it also returns the changes from the rounds which were
// committed and the updates which weren't, so that only those are retried
func writeStatusUpdateRounds(ctx context.Context, rt *runtime.Runtime, statuses []*StatusUpdate) ([]*StatusChange, []*StatusUpdate, error) {
	changes := make([]*StatusChange, 0, len(statuses))
	newURNs := make([]*contactNewURNs, 0)

	if err := writeSentSegments(ctx, rt, statuses); err != nil {
		return nil, statuses, err
	}

	// a single bulk update can only apply one update per message - postgres silently drops the others - so updates for
	// the same message are written in successive rounds, each holding at most one per message, in the order queued
	var unwritten []*StatusUpdate
	var err error

	for len(statuses) > 0 {
		round := make([]*StatusUpdate, 0, len(statuses))
		rest := make([]*StatusUpdate, 0)
		seen := make(map[MsgUUID]bool, len(statuses))

		for _, s := range statuses {
			if seen[s.MsgUUID_] {
				rest = append(rest, s)
			} else {
				seen[s.MsgUUID_] = true
				round = append(round, s)
			}
		}

		var roundChanges []*StatusChange
		var roundNewURNs []*contactNewURNs
		roundChanges, roundNewURNs, err = writeStatusUpdateRound(ctx, rt, round)
		if err != nil {
			unwritten = append(round, rest...)
			break
		}

		changes = append(changes, roundChanges...)
		newURNs = append(newURNs, roundNewURNs...)
		statuses = rest
	}

	// queued after the rounds so that a contact whose statuses span rounds - delivered and read for the same message
	// arriving together - is only queued one task. Best-effort - the statuses themselves are written.
	if len(newURNs) > 0 {
		if err := queueStatusNewURNs(ctx, rt, newURNs); err != nil {
			slog.Error("error queuing new URNs from status updates", "error", err)
		}
	}

	return changes, unwritten, err
}

// writes a set of status updates, containing at most one per message. Returns the changes in message status, and the
// URNs reported by statuses that were written, resolved to the messages' contacts.
//
// Segment reports, and the sender's writes of the messages it wired, lock their messages so that a report which
// overtakes the sender's write is either seen by it, or sees the message wired. Segment reports are written in the same
// transaction as any changes to their messages, so a failure can't leave a segment updated but not its message.
func writeStatusUpdateRound(ctx context.Context, rt *runtime.Runtime, statuses []*StatusUpdate) ([]*StatusChange, []*contactNewURNs, error) {
	locked := make([]*StatusUpdate, 0, len(statuses))
	for _, s := range statuses {
		if s.isSegmentReport() || s.Status_ == MsgStatusWired {
			locked = append(locked, s)
		}
	}
	if len(locked) == 0 {
		changes, newURNs, _, err := updateMsgStatuses(ctx, rt, rt.DB, statuses)
		return changes, newURNs, err
	}

	tx, err := rt.DB.BeginTxx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("error beginning transaction: %w", err)
	}
	defer tx.Rollback()

	if err := lockMsgs(ctx, rt, tx, locked); err != nil {
		return nil, nil, err
	}

	msgUpdates, changes, newURNs, err := writeSegmentReports(ctx, rt, tx, statuses)
	if err != nil {
		return nil, nil, err
	}

	msgChanges, msgNewURNs, overtaken, err := updateMsgStatuses(ctx, rt, tx, msgUpdates)
	if err != nil {
		return nil, nil, err
	}

	overtakenChanges, err := writeOvertakenStatus(ctx, rt, tx, overtaken)
	if err != nil {
		return nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("error committing status updates: %w", err)
	}

	changes = append(append(changes, msgChanges...), overtakenChanges...)
	return changes, append(newURNs, msgNewURNs...), nil
}

// writes status updates, containing at most one per message, to their messages as a single bulk update
func updateMsgStatuses(
	ctx context.Context, rt *runtime.Runtime, db sqlx.QueryerContext, statuses []*StatusUpdate,
) ([]*StatusChange, []*contactNewURNs, []MsgUUID, error) {
	if len(statuses) == 0 {
		return nil, nil, nil, nil
	}

	// rewrite query as a bulk operation
	query, args, err := dbutil.BulkSQL(rt.DB, sqlUpdateMsgByUUID, statuses)
	if err != nil {
		return nil, nil, nil, err
	}

	rows, err := db.QueryxContext(ctx, query, args...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("error writing statuses in bulk: %w", err)
	}
	defer rows.Close()

	statusesByUUID := make(map[MsgUUID]*StatusUpdate, len(statuses))
	for _, s := range statuses {
		statusesByUUID[s.MsgUUID_] = s
	}

	changes := make([]*StatusChange, 0, len(statuses))
	newURNs := make([]*contactNewURNs, 0)
	overtaken := make([]MsgUUID, 0)

	for rows.Next() {
		row := &struct {
			StatusChange
			ContactID ContactID `db:"contact_id"`
			Changed   bool      `db:"changed"`
			Overtaken bool      `db:"overtaken"`
		}{StatusChange: StatusChange{CreatedOn: time.Now()}}

		if err := rows.StructScan(row); err != nil {
			return nil, nil, nil, fmt.Errorf("error scanning status change: %w", err)
		}

		if row.Changed {
			sc := row.StatusChange
			changes = append(changes, &sc)
		}
		if row.Overtaken {
			overtaken = append(overtaken, row.MsgUUID)
		}

		// a status that reported URNs for the recipient is now resolved to a contact we can add them to
		if s := statusesByUUID[row.MsgUUID]; s != nil && len(s.OtherURNs_) > 0 {
			newURNs = append(newURNs, &contactNewURNs{Contact: &Contact{OrgID_: row.OrgID, ID_: row.ContactID, UUID_: row.ContactUUID}, ChannelID: s.ChannelID_, URNs: s.OtherURNs_})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("error reading status changes: %w", err)
	}

	return changes, newURNs, overtaken, nil
}

// contactNewURNs are URNs reported with a status update, resolved to the contact that received the message
type contactNewURNs struct {
	Contact   *Contact
	ChannelID ChannelID
	URNs      []urns.URN
}

// queueStatusNewURNs queues a contact_changed task to append the URNs reported by statuses to their contacts, where
// mailroom will accept them (see appendableURNs).
func queueStatusNewURNs(ctx context.Context, rt *runtime.Runtime, newURNs []*contactNewURNs) error {
	// merge across the batch so a contact is only checked once, as a provider reports the same URNs on every status
	byContact := make(map[ContactID]*contactNewURNs, len(newURNs))
	order := make([]ContactID, 0, len(newURNs))
	for _, n := range newURNs {
		if existing := byContact[n.Contact.ID_]; existing != nil {
			for _, u := range n.URNs {
				if !slices.Contains(existing.URNs, u) {
					existing.URNs = append(existing.URNs, u)
				}
			}
		} else {
			byContact[n.Contact.ID_] = n
			order = append(order, n.Contact.ID_)
		}
	}

	// look up the owners of all the URNs in the batch at once - the common case is that every one is already owned
	// by its contact, as a provider reports the same URNs on every status, and then there's nothing to queue
	keys := make([]urnKey, 0, len(newURNs))
	for _, n := range byContact {
		for _, u := range n.URNs {
			keys = append(keys, urnKey{n.Contact.OrgID_, string(u.Identity())})
		}
	}
	owners, err := lookupURNOwners(ctx, rt, keys)
	if err != nil {
		return err
	}

	rc := rt.VK.Get()
	defer rc.Close()

	for _, contactID := range order {
		n := byContact[contactID]

		toAppend := appendableURNs(rt, n.Contact, n.URNs, owners)
		if err := queueContactNewURNs(ctx, rc, n.Contact.OrgID_, n.Contact.ID_, n.ChannelID, toAppend); err != nil {
			return fmt.Errorf("error queuing contact_changed task: %w", err)
		}
	}
	return nil
}

// StatusChange represents an actual change in status for a message
type StatusChange struct {
	ContactUUID  ContactUUID `db:"contact_uuid"`
	MsgUUID      MsgUUID     `db:"msg_uuid"`
	MsgStatus    MsgStatus   `db:"msg_status"`
	FailedReason null.String `db:"failed_reason"`
	OrgID        OrgID       `db:"org_id"`
	ChannelID    ChannelID   `db:"channel_id"`
	MsgCreatedOn time.Time   `db:"msg_created_on"`
	CreatedOn    time.Time
}

// how long each status item is kept in the history table. A message's status changes are written as separate items
// - one per status - because they can be committed by different instances and arrive at the table out of order, so
// overwriting a single item could leave it showing an older status. Readers reduce the items to the message's latest
// state and treat a message with no status items as sent, so expiring an item can only ever under-claim what happened
// to a message. Failed is the exception - a message that never reached the contact would be shown as sent - so failed
// items are kept forever. Read is the most common terminal state so keeping it for a year rather than forever is the
// bulk of the saving.
var dynamoStatusTTLs = map[MsgStatus]time.Duration{
	MsgStatusWired:     90 * 24 * time.Hour,
	MsgStatusSent:      90 * 24 * time.Hour,
	MsgStatusDelivered: 90 * 24 * time.Hour,
	MsgStatusErrored:   90 * 24 * time.Hour,
	MsgStatusRead:      365 * 24 * time.Hour,
	MsgStatusFailed:    0, // forever
}

func (s *StatusChange) DynamoKey() dynamo.Key {
	return dynamo.Key{PK: fmt.Sprintf("con#%s", s.ContactUUID), SK: fmt.Sprintf("evt#%s#sts#%s", s.MsgUUID, s.MsgStatus)}
}

func (s *StatusChange) MarshalDynamo() (*dynamo.Item, error) {
	data := map[string]any{
		"created_on": s.CreatedOn,
		"status":     statusNames[s.MsgStatus],
	}
	if reason := s.reason(); reason != "" {
		data["reason"] = reason
	}

	item := &dynamo.Item{Key: s.DynamoKey(), OrgID: int(s.OrgID), Data: data}

	if d := dynamoStatusTTLs[s.MsgStatus]; d > 0 {
		ttl := s.CreatedOn.Add(d)
		item.TTL = &ttl
	}

	return item, nil
}

// the client facing names of the statuses, as used in both history items and published events
var statusNames = map[MsgStatus]string{
	MsgStatusWired:     "wired",
	MsgStatusSent:      "sent",
	MsgStatusDelivered: "delivered",
	MsgStatusRead:      "read",
	MsgStatusErrored:   "errored",
	MsgStatusFailed:    "failed",
}

// the client facing reason for this change, or "" if there isn't one
func (s *StatusChange) reason() string {
	if s.MsgStatus == MsgStatusFailed && s.FailedReason == "E" {
		return "error_limit"
	}
	return ""
}

// historyEvent renders this change as the msg_status_changed event published to the contact's history socket
func (s *StatusChange) historyEvent() *events.MsgStatusChanged {
	e := events.NewMsgStatusChanged(events.EventUUID(s.MsgUUID), statusNames[s.MsgStatus], s.reason())
	e.CreatedOn_ = s.CreatedOn
	return e
}
