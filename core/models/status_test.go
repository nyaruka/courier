package models_test

import (
	"cmp"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/gomodule/redigo/redis"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/courier/v26/testsuite"
	"github.com/nyaruka/gocommon/aws/dynamo"
	"github.com/nyaruka/gocommon/aws/dynamo/dyntest"
	"github.com/nyaruka/gocommon/dbutil/assertdb"
	"github.com/nyaruka/gocommon/jsonx"
	"github.com/nyaruka/gocommon/svclogs"
	"github.com/nyaruka/gocommon/urns"
	"github.com/nyaruka/vkutil/assertvk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteStatusUpdates(t *testing.T) {
	ctx, rt := testsuite.Runtime(t)

	defer testsuite.ResetDB(t, rt)

	updates := []*models.StatusUpdate{
		{
			ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
			ChannelID_:   10,
			MsgUUID_:     "0199df0f-9f82-7689-b02d-f34105991321", // message 1
			Status_:      models.MsgStatusSent,
			LogUUID:      "019a6e53-e1e8-7df7-a264-ce2372824e1d",
		},
		{
			ChannelUUID_:        "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
			ChannelID_:          10,
			MsgUUID_:            "0199df10-10dc-7e6e-834b-3d959ece93b2", // message 2
			Status_:             models.MsgStatusErrored,
			LogUUID:             "019a6e54-671f-789a-bbb1-31cddd66c681",
			ExternalIdentifier_: "new-external-id",
		},
		{
			ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
			ChannelID_:   10,
			MsgUUID_:     "019a6e61-a4ce-7e60-86d0-aca6405ddb90", // no such message
			Status_:      models.MsgStatusSent,
			LogUUID:      "019a6e62-81b9-79e5-b654-56e6094692a6",
		},
		{
			ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
			ChannelID_:   10,
			MsgUUID_:     "019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc", // message 3 - outgoing message
			Status_:      models.MsgStatusSent,
			LogUUID:      "019bb2a0-e472-7689-9f80-cb44bd0c7062",
		},
	}

	changes, err := models.WriteStatusUpdates(ctx, rt, updates)
	assert.NoError(t, err)
	if assert.Len(t, changes, 3) {
		sort.Slice(changes, func(i, j int) bool { return cmp.Compare(changes[i].MsgUUID, changes[j].MsgUUID) < 0 })

		assert.Equal(t, models.MsgUUID("0199df0f-9f82-7689-b02d-f34105991321"), changes[0].MsgUUID)
		assert.Equal(t, models.MsgStatus("S"), changes[0].MsgStatus)
		assert.Equal(t, "", string(changes[0].FailedReason))
		assert.Equal(t, models.ContactUUID("a984069d-0008-4d8c-a772-b14a8a6acccc"), changes[0].ContactUUID)
		assert.Equal(t, models.MsgUUID("0199df10-10dc-7e6e-834b-3d959ece93b2"), changes[1].MsgUUID)
		assert.Equal(t, models.MsgStatus("E"), changes[1].MsgStatus)
		assert.Equal(t, "", string(changes[1].FailedReason))
		assert.Equal(t, models.ContactUUID("a984069d-0008-4d8c-a772-b14a8a6acccc"), changes[1].ContactUUID)
		assert.Equal(t, models.MsgUUID("019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc"), changes[2].MsgUUID)
		assert.Equal(t, models.MsgStatus("S"), changes[2].MsgStatus)
		assert.Equal(t, "", string(changes[2].FailedReason))
		assert.Equal(t, models.ContactUUID("a984069d-0008-4d8c-a772-b14a8a6acccc"), changes[2].ContactUUID)
	}

	assertdb.Query(t, rt.DB, `SELECT uuid, status FROM msgs_msg`).Map(map[string]any{
		"0199df0f-9f82-7689-b02d-f34105991321": "S",
		"0199df10-10dc-7e6e-834b-3d959ece93b2": "E",
		"0199df10-9519-7fe2-a29c-c890d1713673": "P",
		"019bb1ca-a92d-78f5-ba61-06aa62f2b41a": "P",
		"019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc": "S",
	})

	// folder is written in step with status - sent messages in the sent folder, errored ones back in the outbox, and
	// the incoming messages left alone in pending
	assertdb.Query(t, rt.DB, `SELECT uuid, folder FROM msgs_msg`).Map(map[string]any{
		"0199df0f-9f82-7689-b02d-f34105991321": "S",
		"0199df10-10dc-7e6e-834b-3d959ece93b2": "O",
		"0199df10-9519-7fe2-a29c-c890d1713673": "P",
		"019bb1ca-a92d-78f5-ba61-06aa62f2b41a": "P",
		"019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc": "S",
	})

	assertdb.Query(t, rt.DB, `SELECT uuid::text, status, external_identifier FROM msgs_msg WHERE uuid= '0199df0f-9f82-7689-b02d-f34105991321'`).
		Columns(map[string]any{
			"uuid":                "0199df0f-9f82-7689-b02d-f34105991321",
			"status":              "S",
			"external_identifier": "ext1",
		})

	assertdb.Query(t, rt.DB, `SELECT uuid::text, status, external_identifier FROM msgs_msg WHERE uuid= '0199df10-10dc-7e6e-834b-3d959ece93b2'`).
		Columns(map[string]any{
			"uuid":                "0199df10-10dc-7e6e-834b-3d959ece93b2",
			"status":              "E",
			"external_identifier": "", // an update's external ID is never written to the msg
		})

	assertdb.Query(t, rt.DB, `SELECT uuid::text, status, external_identifier FROM msgs_msg WHERE uuid= '0199df10-9519-7fe2-a29c-c890d1713673'`).
		Columns(map[string]any{
			"uuid":                "0199df10-9519-7fe2-a29c-c890d1713673",
			"status":              "P",
			"external_identifier": "ext2",
		})

	assertdb.Query(t, rt.DB, `SELECT uuid::text, status, external_identifier FROM msgs_msg WHERE uuid= '019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc'`).
		Columns(map[string]any{
			"uuid":                "019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc",
			"status":              "S",
			"external_identifier": "ext4",
		})

	// write another errored status for message 2 - it's still errored so that isn't a change in status
	changes, err = models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
		{
			ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
			ChannelID_:   10,
			MsgUUID_:     "0199df10-10dc-7e6e-834b-3d959ece93b2",
			Status_:      models.MsgStatusErrored,
			LogUUID:      "019a6e53-e1e8-7df7-a264-ce2372824e1d",
		},
	})
	assert.NoError(t, err)
	assert.Len(t, changes, 0)

	// still errored so still in the outbox, but the attempt was counted
	assertdb.Query(t, rt.DB, `SELECT status, folder, error_count FROM msgs_msg WHERE uuid = '0199df10-10dc-7e6e-834b-3d959ece93b2'`).
		Columns(map[string]any{"status": "E", "folder": "O", "error_count": int64(2)})

	// write yet another errored status for message 2 - this should flip it to failed
	changes, err = models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
		{
			ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
			ChannelID_:   10,
			MsgUUID_:     "0199df10-10dc-7e6e-834b-3d959ece93b2",
			Status_:      models.MsgStatusErrored,
			LogUUID:      "019a6e53-e1e8-7df7-a264-ce2372824e1d",
		},
	})
	assert.NoError(t, err)
	if assert.Len(t, changes, 1) {
		assert.Equal(t, models.MsgUUID("0199df10-10dc-7e6e-834b-3d959ece93b2"), changes[0].MsgUUID)
		assert.Equal(t, models.MsgStatus("F"), changes[0].MsgStatus)
		assert.Equal(t, "E", string(changes[0].FailedReason))
	}

	// the errored status flipped the message to failed so its folder has to have followed it there
	assertdb.Query(t, rt.DB, `SELECT status, folder FROM msgs_msg WHERE uuid = '0199df10-10dc-7e6e-834b-3d959ece93b2'`).
		Columns(map[string]any{"status": "F", "folder": "X"})

	// and an update on an already failed message keeps it failed and in the failed folder
	_, err = models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
		{
			ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
			ChannelID_:   10,
			MsgUUID_:     "0199df10-10dc-7e6e-834b-3d959ece93b2",
			Status_:      models.MsgStatusErrored,
			LogUUID:      "019a6e53-e1e8-7df7-a264-ce2372824e1d",
		},
	})
	assert.NoError(t, err)

	assertdb.Query(t, rt.DB, `SELECT status, folder FROM msgs_msg WHERE uuid = '0199df10-10dc-7e6e-834b-3d959ece93b2'`).
		Columns(map[string]any{"status": "F", "folder": "X"})

	// courier never writes a NULL folder for a message it touches
	assertdb.Query(t, rt.DB, `SELECT count(*) FROM msgs_msg WHERE folder IS NULL`).Returns(0)
}

func TestStatusChanges(t *testing.T) {
	createdOn := time.Date(2025, 11, 10, 16, 14, 30, 123456789, time.UTC)
	ttl90 := createdOn.Add(90 * 24 * time.Hour)
	ttl365 := createdOn.Add(365 * 24 * time.Hour)

	// every status is written as its own item, keyed by the status code, so they can never overwrite each other
	change1 := &models.StatusChange{
		ContactUUID: "a984069d-0008-4d8c-a772-b14a8a6acccc",
		MsgUUID:     "0199df10-10dc-7e6e-834b-3d959ece93b2",
		MsgStatus:   models.MsgStatusSent,
		OrgID:       1,
		CreatedOn:   createdOn,
	}

	assert.Equal(t, dynamo.Key{PK: "con#a984069d-0008-4d8c-a772-b14a8a6acccc", SK: "evt#0199df10-10dc-7e6e-834b-3d959ece93b2#sts#S"}, change1.DynamoKey())

	item1, err := change1.MarshalDynamo()
	assert.NoError(t, err)
	assert.Equal(t, &ttl90, item1.TTL)

	marshaled1, err := attributevalue.MarshalMap(item1)
	assert.NoError(t, err)
	assert.Equal(t, map[string]types.AttributeValue{
		"PK":    &types.AttributeValueMemberS{Value: "con#a984069d-0008-4d8c-a772-b14a8a6acccc"},
		"SK":    &types.AttributeValueMemberS{Value: "evt#0199df10-10dc-7e6e-834b-3d959ece93b2#sts#S"},
		"OrgID": &types.AttributeValueMemberN{Value: "1"},
		"TTL":   &types.AttributeValueMemberN{Value: "1770567270"},
		"Data": &types.AttributeValueMemberM{
			Value: map[string]types.AttributeValue{
				"created_on": &types.AttributeValueMemberS{Value: "2025-11-10T16:14:30.123456789Z"},
				"status":     &types.AttributeValueMemberS{Value: "sent"},
			},
		},
	}, marshaled1)

	// failed is terminal so its item is kept forever
	change2 := &models.StatusChange{
		ContactUUID:  "a984069d-0008-4d8c-a772-b14a8a6acccc",
		MsgUUID:      "0199df10-10dc-7e6e-834b-3d959ece93b2",
		MsgStatus:    models.MsgStatusFailed,
		FailedReason: "E",
		OrgID:        1,
		CreatedOn:    createdOn,
	}

	assert.Equal(t, dynamo.Key{PK: "con#a984069d-0008-4d8c-a772-b14a8a6acccc", SK: "evt#0199df10-10dc-7e6e-834b-3d959ece93b2#sts#F"}, change2.DynamoKey())

	item2, err := change2.MarshalDynamo()
	assert.NoError(t, err)
	assert.Nil(t, item2.TTL)

	marshaled2, err := attributevalue.MarshalMap(item2)
	assert.NoError(t, err)

	assert.Equal(t, map[string]types.AttributeValue{
		"PK":    &types.AttributeValueMemberS{Value: "con#a984069d-0008-4d8c-a772-b14a8a6acccc"},
		"SK":    &types.AttributeValueMemberS{Value: "evt#0199df10-10dc-7e6e-834b-3d959ece93b2#sts#F"},
		"OrgID": &types.AttributeValueMemberN{Value: "1"},
		"Data": &types.AttributeValueMemberM{
			Value: map[string]types.AttributeValue{
				"created_on": &types.AttributeValueMemberS{Value: "2025-11-10T16:14:30.123456789Z"},
				"status":     &types.AttributeValueMemberS{Value: "failed"},
				"reason":     &types.AttributeValueMemberS{Value: "error_limit"},
			},
		},
	}, marshaled2)

	// sent-ish statuses expire after 90 days, read after a year, failed never
	for status, expected := range map[models.MsgStatus]*time.Time{
		models.MsgStatusWired:     &ttl90,
		models.MsgStatusSent:      &ttl90,
		models.MsgStatusDelivered: &ttl90,
		models.MsgStatusErrored:   &ttl90,
		models.MsgStatusRead:      &ttl365,
		models.MsgStatusFailed:    nil,
	} {
		change := &models.StatusChange{
			ContactUUID: "a984069d-0008-4d8c-a772-b14a8a6acccc",
			MsgUUID:     "0199df10-10dc-7e6e-834b-3d959ece93b2",
			MsgStatus:   status,
			OrgID:       1,
			CreatedOn:   createdOn,
		}

		assert.Equal(t, "evt#0199df10-10dc-7e6e-834b-3d959ece93b2#sts#"+string(status), change.DynamoKey().SK, "status %s", status)

		item, err := change.MarshalDynamo()
		assert.NoError(t, err)
		assert.Equal(t, expected, item.TTL, "status %s", status)
	}
}

func TestStatusTransitions(t *testing.T) {
	ctx, rt := testsuite.Runtime(t)

	defer testsuite.ResetDB(t, rt)

	const msgUUID = models.MsgUUID("0199df0f-9f82-7689-b02d-f34105991321") // message 1

	tcs := []struct {
		from         models.MsgStatus
		fromErrors   int
		write        models.MsgStatus
		status       models.MsgStatus
		errors       int
		failedReason string
		sentOn       bool
		changed      bool
	}{
		// queued or wired moves on to anything
		{from: "Q", write: "W", status: "W", sentOn: true, changed: true},
		{from: "Q", write: "F", status: "F", sentOn: false, changed: true},
		{from: "W", write: "S", status: "S", sentOn: true, changed: true},
		{from: "W", write: "D", status: "D", sentOn: true, changed: true},
		{from: "W", write: "R", status: "R", sentOn: true, changed: true},
		{from: "W", write: "F", status: "F", sentOn: false, changed: true},
		{from: "W", write: "E", status: "E", errors: 1, sentOn: false, changed: true},
		{from: "W", write: "W", status: "W", sentOn: true, changed: false},

		// sent doesn't go back to wired
		{from: "S", write: "W", status: "S", sentOn: true, changed: false},
		{from: "S", write: "S", status: "S", sentOn: true, changed: false},
		{from: "S", write: "D", status: "D", sentOn: true, changed: true},
		{from: "S", write: "R", status: "R", sentOn: true, changed: true},
		{from: "S", write: "F", status: "F", sentOn: false, changed: true},
		{from: "S", write: "E", status: "E", errors: 1, sentOn: false, changed: true},

		// delivered only moves on to read or failed
		{from: "D", write: "W", status: "D", sentOn: true, changed: false},
		{from: "D", write: "S", status: "D", sentOn: true, changed: false},
		{from: "D", write: "D", status: "D", sentOn: true, changed: false},
		{from: "D", write: "E", status: "D", sentOn: true, changed: false},
		{from: "D", write: "R", status: "R", sentOn: true, changed: true},
		{from: "D", write: "F", status: "F", sentOn: false, changed: true},

		// read is terminal
		{from: "R", write: "W", status: "R", sentOn: true, changed: false},
		{from: "R", write: "S", status: "R", sentOn: true, changed: false},
		{from: "R", write: "D", status: "R", sentOn: true, changed: false},
		{from: "R", write: "E", status: "R", sentOn: true, changed: false},
		{from: "R", write: "F", status: "R", sentOn: true, changed: false},

		// failed is terminal
		{from: "F", write: "W", status: "F", sentOn: false, changed: false},
		{from: "F", write: "S", status: "F", sentOn: false, changed: false},
		{from: "F", write: "D", status: "F", sentOn: false, changed: false},
		{from: "F", write: "R", status: "F", sentOn: false, changed: false},
		{from: "F", write: "E", status: "F", sentOn: false, changed: false},

		// errored is retried so moves on to anything, and fails once the attempt limit is reached
		{from: "E", fromErrors: 1, write: "W", status: "W", errors: 1, sentOn: true, changed: true},
		{from: "E", fromErrors: 1, write: "S", status: "S", errors: 1, sentOn: true, changed: true},
		{from: "E", fromErrors: 1, write: "D", status: "D", errors: 1, sentOn: true, changed: true},
		{from: "E", fromErrors: 1, write: "F", status: "F", errors: 1, sentOn: false, changed: true},
		{from: "E", fromErrors: 1, write: "E", status: "E", errors: 2, sentOn: false, changed: false},
		{from: "E", fromErrors: 2, write: "E", status: "F", errors: 3, failedReason: "E", sentOn: false, changed: true},
		{from: "E", fromErrors: 2, write: "W", status: "W", errors: 2, sentOn: true, changed: true},
	}

	// a message with no logs yet, one with a NULL array, and one at the cap which only takes updates that change it
	logsSetups := map[string]string{
		"empty": `'{}'`,
		"null":  `NULL`,
		"cap":   `array_fill('019a6e53-0000-7000-8000-000000000000'::uuid, ARRAY[25])`,
	}

	for logs, logsSQL := range logsSetups {
		for _, tc := range tcs {
			desc := fmt.Sprintf("%s -> %s (%s logs)", tc.from, tc.write, logs)

			// an errored message is awaiting a retry
			rt.DB.MustExec(`UPDATE msgs_msg SET status = $1::varchar, error_count = $2, failed_reason = NULL, log_uuids = `+logsSQL+`,
				next_attempt = CASE WHEN $1::varchar = 'E' THEN NOW() ELSE NULL END, modified_on = '2020-01-01T00:00:00Z',
				sent_on = CASE WHEN $1::varchar IN ('W', 'S', 'D', 'R') THEN NOW() ELSE NULL END WHERE uuid = $3`, tc.from, tc.fromErrors, msgUUID)

			changes, err := models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
				{
					ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
					ChannelID_:   10,
					MsgUUID_:     msgUUID,
					Status_:      tc.write,
					LogUUID:      "019a6e53-e1e8-7df7-a264-ce2372824e1d",
				},
			})
			assert.NoError(t, err, desc)

			if tc.changed {
				if assert.Len(t, changes, 1, desc) {
					assert.Equal(t, tc.status, changes[0].MsgStatus, desc)
					assert.Equal(t, tc.failedReason, string(changes[0].FailedReason), desc)
				}
			} else {
				assert.Len(t, changes, 0, desc)
			}

			// the log is recorded on the message even if it didn't change its status, unless it's at the cap, where only
			// updates that change it - its status or its error count - are written at all
			written := logs != "cap" || tc.changed || tc.errors != tc.fromErrors
			expectedLogs := map[string]int64{"empty": 1, "null": 1, "cap": 25}[logs]
			if logs == "cap" && written {
				expectedLogs = 26
			}

			// a message is awaiting a retry exactly whilst it's errored - an errored attempt that was recorded schedules
			// one, a rejected one doesn't, and moving on to any other status (including failing on the last attempt)
			// clears it
			retryScheduled := tc.status == "E"

			assertdb.Query(t, rt.DB, `SELECT status, error_count, COALESCE(failed_reason, '') AS failed_reason, sent_on IS NOT NULL AS sent_on, 
				next_attempt IS NOT NULL AS retry, cardinality(log_uuids) AS logs, modified_on > '2020-01-01T00:00:00Z' AS written 
				FROM msgs_msg WHERE uuid = $1`, msgUUID).
				Columns(map[string]any{
					"status":        string(tc.status),
					"error_count":   int64(tc.errors),
					"failed_reason": tc.failedReason,
					"sent_on":       tc.sentOn,
					"retry":         retryScheduled,
					"logs":          expectedLogs,
					"written":       written,
				}, desc)
		}
	}
}

func TestWriteStatusUpdatesSameMsg(t *testing.T) {
	ctx, rt := testsuite.Runtime(t)

	defer testsuite.ResetDB(t, rt)

	const msgUUID = models.MsgUUID("0199df0f-9f82-7689-b02d-f34105991321") // message 1

	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'Q', sent_on = NULL, log_uuids = '{}' WHERE uuid = $1`, msgUUID)

	// a failed callback from the provider overtakes the sender's wired write and both land in the same batch
	changes, err := models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
		{
			ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
			ChannelID_:   10,
			MsgUUID_:     msgUUID,
			Status_:      models.MsgStatusFailed,
			LogUUID:      "019a6e53-e1e8-7df7-a264-ce2372824e1d",
		},
		{
			ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
			ChannelID_:   10,
			MsgUUID_:     msgUUID,
			Status_:      models.MsgStatusWired,
			LogUUID:      "019a6e54-671f-789a-bbb1-31cddd66c681",
		},
	})
	assert.NoError(t, err)
	if assert.Len(t, changes, 1) {
		assert.Equal(t, models.MsgStatusFailed, changes[0].MsgStatus)
	}

	// message is failed and both updates are recorded on it
	assertdb.Query(t, rt.DB, `SELECT status, sent_on IS NOT NULL AS sent_on, array_to_string(log_uuids, ',') AS logs FROM msgs_msg WHERE uuid = $1`, msgUUID).
		Columns(map[string]any{
			"status":  "F",
			"sent_on": false,
			"logs":    "019a6e53-e1e8-7df7-a264-ce2372824e1d,019a6e54-671f-789a-bbb1-31cddd66c681",
		})

	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'Q', sent_on = NULL, log_uuids = '{}' WHERE uuid = $1`, msgUUID)

	// sent and delivered callbacks landing in the same batch are each applied in turn
	changes, err = models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
		{
			ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
			ChannelID_:   10,
			MsgUUID_:     msgUUID,
			Status_:      models.MsgStatusSent,
			LogUUID:      "019a6e53-e1e8-7df7-a264-ce2372824e1d",
		},
		{
			ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
			ChannelID_:   10,
			MsgUUID_:     msgUUID,
			Status_:      models.MsgStatusDelivered,
			LogUUID:      "019a6e54-671f-789a-bbb1-31cddd66c681",
		},
	})
	assert.NoError(t, err)
	if assert.Len(t, changes, 2) {
		assert.Equal(t, models.MsgStatusSent, changes[0].MsgStatus)
		assert.Equal(t, models.MsgStatusDelivered, changes[1].MsgStatus)
	}

	assertdb.Query(t, rt.DB, `SELECT status, sent_on IS NOT NULL AS sent_on, array_to_string(log_uuids, ',') AS logs FROM msgs_msg WHERE uuid = $1`, msgUUID).
		Columns(map[string]any{
			"status":  "D",
			"sent_on": true,
			"logs":    "019a6e53-e1e8-7df7-a264-ce2372824e1d,019a6e54-671f-789a-bbb1-31cddd66c681",
		})
}

func TestWriteStatusUpdatesLogCap(t *testing.T) {
	ctx, rt := testsuite.Runtime(t)

	defer testsuite.ResetDB(t, rt)

	const msgUUID = models.MsgUUID("0199df0f-9f82-7689-b02d-f34105991321") // message 1

	// a wired message which has already reached the cap
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'W', error_count = 0, next_attempt = NULL,
	                 log_uuids = array_fill('019a6e53-0000-7000-8000-000000000000'::uuid, ARRAY[25]) WHERE uuid = $1`, msgUUID)

	write := func(statuses ...models.MsgStatus) []models.MsgStatus {
		updates := make([]*models.StatusUpdate, len(statuses))
		for i, status := range statuses {
			updates[i] = &models.StatusUpdate{
				ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
				ChannelID_:   10,
				MsgUUID_:     msgUUID,
				Status_:      status,
				LogUUID:      svclogs.UUID(fmt.Sprintf("019a6e54-0000-7000-8000-%012d", i)),
			}
		}
		changes, err := models.WriteStatusUpdates(ctx, rt, updates)
		assert.NoError(t, err)

		changed := make([]models.MsgStatus, len(changes))
		for i, c := range changes {
			changed[i] = c.MsgStatus
		}
		return changed
	}
	assertMsg := func(status string, errors, logs int, retry bool) {
		t.Helper()
		assertdb.Query(t, rt.DB, `SELECT status, error_count, cardinality(log_uuids) AS logs, next_attempt IS NOT NULL AS retry
		                           FROM msgs_msg WHERE uuid = $1`, msgUUID).
			Columns(map[string]any{"status": status, "error_count": int64(errors), "logs": int64(logs), "retry": retry})
	}
	mailroomRetries := func() {
		rt.DB.MustExec(`UPDATE msgs_msg SET status = 'Q', folder = 'O', next_attempt = NULL WHERE uuid = $1`, msgUUID)
	}

	// replayed callbacks are ignored
	assert.Empty(t, write("W", "W", "W"))
	assertMsg("W", 0, 25, false)

	// but an errored send is retried, and a successful resend clears the retry
	assert.Equal(t, []models.MsgStatus{"E"}, write("E"))
	assertMsg("E", 1, 26, true)
	mailroomRetries()
	assert.Equal(t, []models.MsgStatus{"W"}, write("W", "W"))
	assertMsg("W", 1, 27, false)

	// and errored sends still reach the attempt limit
	assert.Equal(t, []models.MsgStatus{"E", "F"}, write("E", "E", "E"))
	assertMsg("F", 3, 29, false)

	// after which nothing more is recorded
	assert.Empty(t, write("W", "D", "E"))
	assertMsg("F", 3, 29, false)
}

func TestWriteStatusUpdatesOtherURNs(t *testing.T) {
	ctx, rt := testsuite.Runtime(t)

	defer testsuite.ResetDB(t, rt)
	defer testsuite.ResetValkey(t, rt)

	rc := rt.VK.Get()
	defer rc.Close()

	newStatus := func(msgUUID models.MsgUUID, status models.MsgStatus, otherURN urns.URN) *models.StatusUpdate {
		s := &models.StatusUpdate{
			ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d",
			ChannelID_:   10,
			MsgUUID_:     msgUUID,
			Status_:      status,
			LogUUID:      "019a6e53-e1e8-7df7-a264-ce2372824e1d",
		}
		return s.WithOtherURN(otherURN)
	}
	assertQueuedNewURN := func(urn string) {
		assertvk.LLen(t, rc, "c:1:100", 1)

		data, err := redis.Bytes(rc.Do("LPOP", "c:1:100"))
		assert.NoError(t, err)

		var task map[string]any
		jsonx.MustUnmarshal(data, &task)
		assert.Equal(t, "contact_changed", task["type"])
		assert.Equal(t, map[string]any{
			"channel_id": float64(10),
			"new_urn":    map[string]any{"value": urn, "action": "append"},
		}, task["task"])
	}

	// statuses for two messages to the same contact reporting the same URN, which nobody has yet - including
	// delivered and read for the same message, which are written in separate rounds
	_, err := models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
		newStatus("0199df0f-9f82-7689-b02d-f34105991321", models.MsgStatusDelivered, "whatsapp:US.1234"),
		newStatus("0199df0f-9f82-7689-b02d-f34105991321", models.MsgStatusRead, "whatsapp:US.1234"),
		newStatus("019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc", models.MsgStatusDelivered, "whatsapp:US.1234"),
		newStatus("019a6e61-a4ce-7e60-86d0-aca6405ddb90", models.MsgStatusDelivered, "whatsapp:US.5678"), // no such message
	})
	assert.NoError(t, err)

	// a single task to add the URN to the contact
	assertQueuedNewURN("whatsapp:US.1234")

	// once the contact has the URN, further statuses reporting it don't queue anything
	rt.DB.MustExec(`INSERT INTO contacts_contacturn("identity", "path", "scheme", "priority", "contact_id", "org_id") VALUES('whatsapp:US.1234', 'US.1234', 'whatsapp', 50, 100, 1)`)

	_, err = models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
		newStatus("0199df0f-9f82-7689-b02d-f34105991321", models.MsgStatusRead, "whatsapp:US.1234"),
	})
	assert.NoError(t, err)

	assertvk.LLen(t, rc, "c:1:100", 0)

	// a URN owned by a contact with no other URNs is queued, as mailroom will reassign it
	rt.DB.MustExec(`INSERT INTO contacts_contact("id", "status", "created_on", "modified_on", "uuid", "created_by_id", "modified_by_id", "org_id") VALUES(101, 'A', NOW(), NOW(), 'c7e8f5d2-6a3b-4e1f-9d2c-8b5a4f3e2d1c', 1, 1, 1)`)
	rt.DB.MustExec(`INSERT INTO contacts_contacturn("identity", "path", "scheme", "priority", "contact_id", "org_id") VALUES('whatsapp:US.2345', 'US.2345', 'whatsapp', 50, 101, 1)`)

	_, err = models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
		newStatus("0199df0f-9f82-7689-b02d-f34105991321", models.MsgStatusRead, "whatsapp:US.2345"),
	})
	assert.NoError(t, err)

	assertQueuedNewURN("whatsapp:US.2345")

	// a URN owned by a contact with other URNs isn't, as mailroom would refuse to append it
	rt.DB.MustExec(`INSERT INTO contacts_contacturn("identity", "path", "scheme", "priority", "contact_id", "org_id") VALUES('tel:+12065550101', '+12065550101', 'tel', 40, 101, 1)`)

	_, err = models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
		newStatus("0199df0f-9f82-7689-b02d-f34105991321", models.MsgStatusRead, "whatsapp:US.2345"),
	})
	assert.NoError(t, err)

	assertvk.LLen(t, rc, "c:1:100", 0)
	assert.Equal(t, 1, rt.Stats.Extract().URNConflicts)

	// a report on a part of a wired message reports URNs too, whether or not it changes the message's status
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'W' WHERE uuid = '019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc'`)
	partReport := func(partID string, status models.MsgStatus, otherURN urns.URN) *models.StatusUpdate {
		return newStatus("019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc", status, otherURN).WithPartID(partID)
	}

	_, err = models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
		partReport("p1", models.MsgStatusWired, "whatsapp:US.3456"),
		partReport("p2", models.MsgStatusWired, "whatsapp:US.3456"),
	})
	assert.NoError(t, err)

	assertQueuedNewURN("whatsapp:US.3456")
}

func TestFailedMsgTallies(t *testing.T) {
	ctx, rt := testsuite.Runtime(t)
	testsuite.ResetDB(t, rt)
	testsuite.ResetValkey(t, rt)

	defer testsuite.ResetDB(t, rt)

	vc := rt.VK.Get()
	defer vc.Close()

	kn, err := models.GetChannel(ctx, "KN", "dbc126ed-66bc-4e28-b67b-81dc3327c95d")
	assert.NoError(t, err)

	// tallies are by the UTC day the message was created on, rather than the day it failed
	rt.DB.MustExec(`UPDATE msgs_msg SET created_on = '2026-11-03 23:30:00-02' WHERE direction = 'O'`)

	writeStatus := func(uuid models.MsgUUID, status models.MsgStatus) {
		clog := models.NewChannelLog(models.ChannelLogTypeMsgStatus, kn, nil, nil)
		assert.NoError(t, models.WriteStatusUpdate(ctx, rt, models.NewSendStatusUpdate(kn, uuid, status, clog)))
		models.FlushStatusWriter()
	}

	// statuses other than failed aren't counted
	writeStatus("0199df0f-9f82-7689-b02d-f34105991321", models.MsgStatusSent)
	writeStatus("0199df10-10dc-7e6e-834b-3d959ece93b2", models.MsgStatusErrored)

	assertvk.HGetAll(t, vc, "{tallies}:live", map[string]string{})

	// a message failed outright is counted once, however many times it's reported
	writeStatus("0199df0f-9f82-7689-b02d-f34105991321", models.MsgStatusFailed)
	writeStatus("0199df0f-9f82-7689-b02d-f34105991321", models.MsgStatusFailed)

	assertvk.HGetAll(t, vc, "{tallies}:live", map[string]string{"C10|text:failed@2026-11-04": "1"})

	// as is one which fails by reaching the error limit
	writeStatus("0199df10-10dc-7e6e-834b-3d959ece93b2", models.MsgStatusErrored)
	assertvk.HGetAll(t, vc, "{tallies}:live", map[string]string{"C10|text:failed@2026-11-04": "1"})

	writeStatus("0199df10-10dc-7e6e-834b-3d959ece93b2", models.MsgStatusErrored)
	assertdb.Query(t, rt.DB, `SELECT status FROM msgs_msg WHERE uuid = '0199df10-10dc-7e6e-834b-3d959ece93b2'`).Returns("F")
	assertvk.HGetAll(t, vc, "{tallies}:live", map[string]string{"C10|text:failed@2026-11-04": "2"})

	// a delivered message which the provider then reports as failed is counted too, and failures written together are
	// counted by their own channels and days
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'D' WHERE uuid = '019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc'`)
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'W', channel_id = 11 WHERE uuid = '0199df0f-9f82-7689-b02d-f34105991321'`)
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'W', error_count = 0, failed_reason = NULL, created_on = '2026-11-06 12:00:00+00' WHERE uuid = '0199df10-10dc-7e6e-834b-3d959ece93b2'`)

	fba, err := models.GetChannel(ctx, "FBA", "dbc126ed-66bc-4e28-b67b-81dc3327c96a")
	assert.NoError(t, err)

	for _, s := range []struct {
		channel *models.Channel
		uuid    models.MsgUUID
	}{
		{kn, "019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc"},
		{fba, "0199df0f-9f82-7689-b02d-f34105991321"},
		{kn, "0199df10-10dc-7e6e-834b-3d959ece93b2"},
	} {
		clog := models.NewChannelLog(models.ChannelLogTypeMsgStatus, s.channel, nil, nil)
		assert.NoError(t, models.WriteStatusUpdate(ctx, rt, models.NewSendStatusUpdate(s.channel, s.uuid, models.MsgStatusFailed, clog)))
	}
	models.FlushStatusWriter()

	assertvk.HGetAll(t, vc, "{tallies}:live", map[string]string{
		"C10|text:failed@2026-11-04": "3",
		"C10|text:failed@2026-11-06": "1",
		"C11|text:failed@2026-11-04": "1",
	})
}

// returns the msg statuses recorded in history since it was last read, as msg UUID and status
func readStatusHistory(t *testing.T, rt *runtime.Runtime) []string {
	rt.Dynamo.History.Flush()
	items := dyntest.ScanAll(t, rt.Dynamo.History.Client(), rt.Dynamo.History.Table())
	dyntest.Truncate(t, rt.Dynamo.History.Client(), rt.Dynamo.History.Table())

	statuses := make([]string, 0, len(items))
	for _, item := range items {
		if msgStatus, ok := strings.CutPrefix(item.SK, "evt#"); ok {
			statuses = append(statuses, strings.Replace(msgStatus, "#sts#", ":", 1))
		}
	}
	sort.Strings(statuses)
	return statuses
}

func TestWriteStatusUpdatesSegments(t *testing.T) {
	ctx, rt := testsuite.Runtime(t)

	defer testsuite.ResetDB(t, rt)
	defer testsuite.ResetValkey(t, rt)

	kn, err := models.GetChannel(ctx, "KN", "dbc126ed-66bc-4e28-b67b-81dc3327c95d")
	assert.NoError(t, err)

	const msg1 = models.MsgUUID("0199df0f-9f82-7689-b02d-f34105991321")
	const msg2 = models.MsgUUID("019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc")
	const msg3 = models.MsgUUID("0199df10-10dc-7e6e-834b-3d959ece93b2")

	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'Q', external_identifier = NULL, log_uuids = '{}' WHERE direction = 'O'`)
	readStatusHistory(t, rt)

	writeStatus := func(s *models.StatusUpdate) {
		assert.NoError(t, models.WriteStatusUpdate(ctx, rt, s))
		models.FlushStatusWriter()
	}
	sent := func(msgUUID models.MsgUUID, extIDs ...string) {
		clog := models.NewChannelLog(models.ChannelLogTypeMsgSend, kn, nil, nil)
		s := models.NewSendStatusUpdate(kn, msgUUID, models.MsgStatusWired, clog)
		s.SetSentExternalIDs(extIDs)
		writeStatus(s)
	}
	report := func(extID string, status models.MsgStatus) {
		clog := models.NewChannelLog(models.ChannelLogTypeMsgStatus, kn, nil, nil)
		writeStatus(models.NewStatusUpdateByExternalID(kn, extID, status, clog))
	}
	assertSegments := func(msgUUID models.MsgUUID, expected map[string]any) {
		t.Helper()
		assertdb.Query(t, rt.DB, `SELECT sg.external_identifier, sg.status FROM msgs_msgsegment sg JOIN msgs_msg m ON m.id = sg.msg_id WHERE m.uuid = $1`, msgUUID).Map(expected)
	}
	assertMsg := func(msgUUID models.MsgUUID, status string, logs int) {
		t.Helper()
		assertdb.Query(t, rt.DB, `SELECT status, external_identifier, cardinality(log_uuids) AS logs FROM msgs_msg WHERE uuid = $1`, msgUUID).
			Columns(map[string]any{"status": status, "external_identifier": nil, "logs": int64(logs)})
	}
	assertHistory := func(expected ...string) {
		t.Helper()
		assert.ElementsMatch(t, expected, readStatusHistory(t, rt))
	}

	// a multi-part send records a segment for each distinct external ID, and none of them on the msg
	sent(msg1, "p1", "p2", "p2", "p3")
	assertSegments(msg1, map[string]any{"p1": "W", "p2": "W", "p3": "W"})
	assertMsg(msg1, "W", 1)
	assertHistory(string(msg1) + ":W")

	// a single part send records just the one
	sent(msg2, "q1")
	assertSegments(msg2, map[string]any{"q1": "W"})
	assertHistory(string(msg2) + ":W")

	// a report on a later part is resolved, and recorded on that segment rather than the msg
	report("p2", models.MsgStatusSent)
	assertSegments(msg1, map[string]any{"p1": "W", "p2": "S", "p3": "W"})
	assertMsg(msg1, "W", 1)
	assertdb.Query(t, rt.DB, `SELECT cardinality(log_uuids) FROM msgs_msgsegment WHERE external_identifier = 'p2'`).Returns(int64(1))
	assertHistory()

	// the msg's status, derived from its segments, only moves on once every part has, and that's recorded in its
	// history but not on the msg itself
	report("p1", models.MsgStatusSent)
	assertHistory()
	report("p3", models.MsgStatusDelivered)
	assertMsg(msg1, "W", 1)
	assertHistory(string(msg1) + ":S")

	// delivery of some parts doesn't deliver the msg
	report("p1", models.MsgStatusDelivered)
	assertSegments(msg1, map[string]any{"p1": "D", "p2": "S", "p3": "D"})
	assertHistory()

	// segments only move forward
	report("p1", models.MsgStatusSent)
	assertSegments(msg1, map[string]any{"p1": "D", "p2": "S", "p3": "D"})

	report("p2", models.MsgStatusDelivered)
	assertMsg(msg1, "W", 1)
	assertHistory(string(msg1) + ":D")

	// a failed part fails the msg itself, even when the others are delivered
	report("p3", models.MsgStatusFailed)
	assertSegments(msg1, map[string]any{"p1": "D", "p2": "D", "p3": "F"})
	assertdb.Query(t, rt.DB, `SELECT status, folder FROM msgs_msg WHERE uuid = $1`, msg1).Columns(map[string]any{"status": "F", "folder": "X"})
	assertHistory(string(msg1) + ":F")

	// once the valkey cache is gone, segments are still resolved from the database
	testsuite.ResetValkey(t, rt)
	report("q1", models.MsgStatusDelivered)
	assertSegments(msg2, map[string]any{"q1": "D"})
	assertMsg(msg2, "W", 1)
	assertHistory(string(msg2) + ":D")

	// a msg sent before segments were recorded can't be found by its own external ID
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'W', external_identifier = 'old1' WHERE uuid = $1`, msg3)
	report("old1", models.MsgStatusSent)
	assertdb.Query(t, rt.DB, `SELECT status FROM msgs_msg WHERE uuid = $1`, msg3).Returns("W")
	assertSegments(msg3, map[string]any{})
	assertHistory()

	// and one given a status past wired before statuses were derived from segments only has its segment updated
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'S' WHERE uuid = $1`, msg3)
	rt.DB.MustExec(`INSERT INTO msgs_msgsegment(channel_id, external_identifier, msg_id, status) SELECT channel_id, 'old2', id, 'S' FROM msgs_msg WHERE uuid = $1`, msg3)
	report("old2", models.MsgStatusDelivered)
	assertdb.Query(t, rt.DB, `SELECT status FROM msgs_msg WHERE uuid = $1`, msg3).Returns("S")
	assertSegments(msg3, map[string]any{"old2": "D"})
	assertHistory()

	// but a failed part still fails it
	report("old2", models.MsgStatusFailed)
	assertdb.Query(t, rt.DB, `SELECT status, folder FROM msgs_msg WHERE uuid = $1`, msg3).Columns(map[string]any{"status": "F", "folder": "X"})
	assertHistory(string(msg3) + ":F")

	// a msg which is sent again loses the segments of its earlier attempt
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'Q' WHERE uuid = $1`, msg1)
	sent(msg1, "r1", "p1")
	assertSegments(msg1, map[string]any{"r1": "W", "p1": "D"})
	assertHistory(string(msg1) + ":W")
	report("r1", models.MsgStatusDelivered)
	assertMsg(msg1, "W", 2)
	assertHistory(string(msg1) + ":D")

	// a report for an unknown external ID writes nothing
	report("xxx", models.MsgStatusDelivered)
	assertdb.Query(t, rt.DB, `SELECT count(*) FROM msgs_msgsegment WHERE external_identifier = 'xxx'`).Returns(0)
	assertHistory()
}

func TestWriteStatusUpdatesSegmentReportsSameBatch(t *testing.T) {
	ctx, rt := testsuite.Runtime(t)

	defer testsuite.ResetDB(t, rt)

	const msgUUID = models.MsgUUID("0199df0f-9f82-7689-b02d-f34105991321")

	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'Q', external_identifier = NULL, log_uuids = '{}' WHERE uuid = $1`, msgUUID)

	newStatus := func(status models.MsgStatus, extID string, logUUID svclogs.UUID) *models.StatusUpdate {
		return &models.StatusUpdate{ChannelUUID_: "dbc126ed-66bc-4e28-b67b-81dc3327c95d", ChannelID_: 10, MsgUUID_: msgUUID, Status_: status, ExternalIdentifier_: extID, LogUUID: logUUID}
	}
	changeStatuses := func(changes []*models.StatusChange) []models.MsgStatus {
		statuses := make([]models.MsgStatus, len(changes))
		for i, c := range changes {
			statuses[i] = c.MsgStatus
		}
		return statuses
	}
	sent := newStatus(models.MsgStatusWired, "", "019a6e53-e1e8-7df7-a264-ce2372824e1d")
	sent.SetSentExternalIDs([]string{"p1", "p2"})

	// a report on the first part overtakes the sender's write, and reports on both parts land in the same batch
	changes, err := models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
		newStatus(models.MsgStatusDelivered, "p1", "019a6e54-671f-789a-bbb1-31cddd66c681"),
		sent,
		newStatus(models.MsgStatusDelivered, "p2", "019a6e54-671f-789a-bbb1-31cddd66c682"),
	})
	assert.NoError(t, err)

	// the first report can't change the msg before it's wired, and once it is, the second delivers it
	assert.Equal(t, []models.MsgStatus{"W", "D"}, changeStatuses(changes))

	assertdb.Query(t, rt.DB, `SELECT external_identifier, status FROM msgs_msgsegment`).Map(map[string]any{"p1": "D", "p2": "D"})
	assertdb.Query(t, rt.DB, `SELECT status, external_identifier, array_to_string(log_uuids, ',') AS logs FROM msgs_msg WHERE uuid = $1`, msgUUID).
		Columns(map[string]any{"status": "W", "external_identifier": nil, "logs": "019a6e53-e1e8-7df7-a264-ce2372824e1d"})

	// reports on every part which overtake the sender's write, in an earlier batch, are picked up by that write
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'Q' WHERE uuid = $1`, msgUUID)
	rt.DB.MustExec(`DELETE FROM msgs_msgsegment`)

	changes, err = models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{
		newStatus(models.MsgStatusDelivered, "p1", "019a6e54-671f-789a-bbb1-31cddd66c683"),
		newStatus(models.MsgStatusSent, "p2", "019a6e54-671f-789a-bbb1-31cddd66c684"),
	})
	assert.NoError(t, err)
	assert.Empty(t, changes)

	changes, err = models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{sent})
	assert.NoError(t, err)
	assert.Equal(t, []models.MsgStatus{"W", "S"}, changeStatuses(changes))

	// and a failed part which overtakes it fails the msg
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'Q' WHERE uuid = $1`, msgUUID)
	rt.DB.MustExec(`DELETE FROM msgs_msgsegment`)

	_, err = models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{newStatus(models.MsgStatusFailed, "p2", "019a6e54-671f-789a-bbb1-31cddd66c685")})
	assert.NoError(t, err)

	changes, err = models.WriteStatusUpdates(ctx, rt, []*models.StatusUpdate{sent})
	assert.NoError(t, err)
	assert.Equal(t, []models.MsgStatus{"W", "F"}, changeStatuses(changes))
	assertdb.Query(t, rt.DB, `SELECT status, folder FROM msgs_msg WHERE uuid = $1`, msgUUID).Columns(map[string]any{"status": "F", "folder": "X"})
}

func TestWriteStatusUpdatesPartReportByUUID(t *testing.T) {
	ctx, rt := testsuite.Runtime(t)

	defer testsuite.ResetDB(t, rt)
	defer testsuite.ResetValkey(t, rt)

	kn, err := models.GetChannel(ctx, "KN", "dbc126ed-66bc-4e28-b67b-81dc3327c95d")
	assert.NoError(t, err)

	const msgUUID = models.MsgUUID("0199df0f-9f82-7689-b02d-f34105991321")

	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'Q', external_identifier = NULL, log_uuids = '{}' WHERE uuid = $1`, msgUUID)
	readStatusHistory(t, rt)

	write := func(s *models.StatusUpdate) {
		assert.NoError(t, models.WriteStatusUpdate(ctx, rt, s))
		models.FlushStatusWriter()
	}
	newClog := func() *models.ChannelLog { return models.NewChannelLog(models.ChannelLogTypeMsgStatus, kn, nil, nil) }

	sent := models.NewSendStatusUpdate(kn, msgUUID, models.MsgStatusWired, newClog())
	sent.SetSentExternalIDs([]string{"p1", "p2"})
	write(sent)
	readStatusHistory(t, rt)

	// a report keyed by msg UUID which says which part it's about is recorded on that part's segment
	write(models.NewStatusUpdate(kn, msgUUID, models.MsgStatusDelivered, newClog()).WithPartID("p2"))

	assertdb.Query(t, rt.DB, `SELECT external_identifier, status FROM msgs_msgsegment`).Map(map[string]any{"p1": "W", "p2": "D"})
	assertdb.Query(t, rt.DB, `SELECT status, external_identifier, cardinality(log_uuids) AS logs FROM msgs_msg WHERE uuid = $1`, msgUUID).
		Columns(map[string]any{"status": "W", "external_identifier": nil, "logs": int64(1)})
	assert.Empty(t, readStatusHistory(t, rt))

	write(models.NewStatusUpdate(kn, msgUUID, models.MsgStatusDelivered, newClog()).WithPartID("p1"))
	assertdb.Query(t, rt.DB, `SELECT status FROM msgs_msg WHERE uuid = $1`, msgUUID).Returns("W")
	assert.Equal(t, []string{string(msgUUID) + ":D"}, readStatusHistory(t, rt))

	// an errored report on a part goes to the msg, without its external ID
	write(models.NewStatusUpdate(kn, msgUUID, models.MsgStatusErrored, newClog()).WithPartID("p2"))
	assertdb.Query(t, rt.DB, `SELECT status, external_identifier FROM msgs_msg WHERE uuid = $1`, msgUUID).
		Columns(map[string]any{"status": "E", "external_identifier": nil})

	// and one without a part ID is recorded on a segment for the whole msg
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'W' WHERE uuid = $1`, msgUUID)
	write(models.NewStatusUpdate(kn, msgUUID, models.MsgStatusSent, newClog()).WithPartID(""))
	assertdb.Query(t, rt.DB, `SELECT status FROM msgs_msg WHERE uuid = $1`, msgUUID).Returns("W")
	assertdb.Query(t, rt.DB, `SELECT external_identifier, status FROM msgs_msgsegment`).Map(map[string]any{"p1": "D", "p2": "D", string(msgUUID): "S"})
	rt.DB.MustExec(`DELETE FROM msgs_msgsegment WHERE external_identifier = $1`, string(msgUUID))

	// a wired msg with no segments, e.g. sent before they were recorded, gets one from the report
	rt.DB.MustExec(`DELETE FROM msgs_msgsegment`)
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'W' WHERE uuid = $1`, msgUUID)
	readStatusHistory(t, rt)
	write(models.NewStatusUpdate(kn, msgUUID, models.MsgStatusDelivered, newClog()).WithPartID("p3"))
	assertdb.Query(t, rt.DB, `SELECT external_identifier, status FROM msgs_msgsegment`).Map(map[string]any{"p3": "D"})
	assertdb.Query(t, rt.DB, `SELECT status FROM msgs_msg WHERE uuid = $1`, msgUUID).Returns("W")
	assert.Equal(t, []string{string(msgUUID) + ":D"}, readStatusHistory(t, rt))

	// a failed part of an errored msg fails it rather than leaving it to be retried, but not one queued to be resent
	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'Q' WHERE uuid = $1`, msgUUID)
	write(models.NewStatusUpdate(kn, msgUUID, models.MsgStatusFailed, newClog()).WithPartID("p3"))
	assertdb.Query(t, rt.DB, `SELECT status FROM msgs_msg WHERE uuid = $1`, msgUUID).Returns("Q")

	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'E' WHERE uuid = $1`, msgUUID)
	rt.DB.MustExec(`UPDATE msgs_msgsegment SET status = 'D'`)
	write(models.NewStatusUpdate(kn, msgUUID, models.MsgStatusFailed, newClog()).WithPartID("p3"))
	assertdb.Query(t, rt.DB, `SELECT status, folder FROM msgs_msg WHERE uuid = $1`, msgUUID).Columns(map[string]any{"status": "F", "folder": "X"})
}

func TestWriteStatusUpdatesSinglePart(t *testing.T) {
	ctx, rt := testsuite.Runtime(t)

	defer testsuite.ResetDB(t, rt)
	defer testsuite.ResetValkey(t, rt)

	kn, err := models.GetChannel(ctx, "KN", "dbc126ed-66bc-4e28-b67b-81dc3327c95d")
	assert.NoError(t, err)

	const msg1 = models.MsgUUID("0199df0f-9f82-7689-b02d-f34105991321")
	const msg2 = models.MsgUUID("019bb29e-b2c6-7e5f-b980-ccb3e9e21fbc")

	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'Q', external_identifier = NULL, log_uuids = '{}' WHERE direction = 'O'`)

	write := func(s *models.StatusUpdate) {
		assert.NoError(t, models.WriteStatusUpdate(ctx, rt, s))
		models.FlushStatusWriter()
	}
	newClog := func() *models.ChannelLog { return models.NewChannelLog(models.ChannelLogTypeMsgStatus, kn, nil, nil) }
	assertSegments := func(msgUUID models.MsgUUID, expected map[string]any) {
		t.Helper()
		assertdb.Query(t, rt.DB, `SELECT sg.external_identifier, sg.status FROM msgs_msgsegment sg JOIN msgs_msg m ON m.id = sg.msg_id WHERE m.uuid = $1`, msgUUID).Map(expected)
	}

	// a send which returned no external IDs records no segments
	write(models.NewSendStatusUpdate(kn, msg1, models.MsgStatusWired, newClog()))
	assertSegments(msg1, map[string]any{})
	readStatusHistory(t, rt)

	// a report on the whole msg is recorded on a segment keyed by its UUID, which the msg takes the status of
	write(models.NewStatusUpdate(kn, msg1, models.MsgStatusSent, newClog()))
	assertSegments(msg1, map[string]any{string(msg1): "S"})
	write(models.NewStatusUpdate(kn, msg1, models.MsgStatusDelivered, newClog()))
	assertSegments(msg1, map[string]any{string(msg1): "D"})
	assertdb.Query(t, rt.DB, `SELECT status, external_identifier, cardinality(log_uuids) AS logs FROM msgs_msg WHERE uuid = $1`, msg1).
		Columns(map[string]any{"status": "W", "external_identifier": nil, "logs": int64(1)})
	assert.Equal(t, []string{string(msg1) + ":D", string(msg1) + ":S"}, readStatusHistory(t, rt))

	// an errored report still goes to the msg alone
	write(models.NewSendStatusUpdate(kn, msg2, models.MsgStatusWired, newClog()))
	write(models.NewStatusUpdate(kn, msg2, models.MsgStatusErrored, newClog()))
	assertSegments(msg2, map[string]any{})
	assertdb.Query(t, rt.DB, `SELECT status, external_identifier FROM msgs_msg WHERE uuid = $1`, msg2).
		Columns(map[string]any{"status": "E", "external_identifier": nil})
}

func TestSetSentExternalIDs(t *testing.T) {
	ctx, _ := testsuite.Runtime(t)

	kn, err := models.GetChannel(ctx, "KN", "dbc126ed-66bc-4e28-b67b-81dc3327c95d")
	assert.NoError(t, err)

	s := models.NewSendStatusUpdate(kn, "0199df0f-9f82-7689-b02d-f34105991321", models.MsgStatusWired, models.NewChannelLog(models.ChannelLogTypeMsgSend, kn, nil, nil))
	s.SetSentExternalIDs([]string{"", "p1", "p2", "p1"})
	assert.Equal(t, []string{"p1", "p2"}, s.SentExternalIDs())
	assert.Equal(t, "", s.ExternalIdentifier())
}

func TestErroredReportByExternalIDClearsSent(t *testing.T) {
	ctx, rt := testsuite.Runtime(t)

	defer testsuite.ResetDB(t, rt)
	defer testsuite.ResetValkey(t, rt)

	kn, err := models.GetChannel(ctx, "KN", "dbc126ed-66bc-4e28-b67b-81dc3327c95d")
	require.NoError(t, err)

	const msgUUID = models.MsgUUID("0199df0f-9f82-7689-b02d-f34105991321")

	rt.DB.MustExec(`UPDATE msgs_msg SET status = 'Q', external_identifier = NULL, log_uuids = '{}' WHERE direction = 'O'`)

	// the message is wired and marked as sent, as the sender does
	wired := models.NewSendStatusUpdate(kn, msgUUID, models.MsgStatusWired, models.NewChannelLog(models.ChannelLogTypeMsgSend, kn, nil, nil))
	wired.SetSentExternalIDs([]string{"ext1"})
	require.NoError(t, models.WriteStatusUpdate(ctx, rt, wired))
	models.FlushStatusWriter()

	vc := rt.VK.Get()
	defer vc.Close()
	require.NoError(t, models.SentMsgs.Add(ctx, vc, string(msgUUID)))

	// the provider reports it errored by its external id, which must clear the flag so that the retry isn't skipped
	clog := models.NewChannelLog(models.ChannelLogTypeMsgStatus, kn, nil, nil)
	require.NoError(t, models.WriteStatusUpdate(ctx, rt, models.NewStatusUpdateByExternalID(kn, "ext1", models.MsgStatusErrored, clog)))
	models.FlushStatusWriter()

	assertdb.Query(t, rt.DB, `SELECT status FROM msgs_msg WHERE uuid = $1`, msgUUID).Returns("E")

	sent, err := models.WasMsgSent(ctx, rt, msgUUID)
	require.NoError(t, err)
	assert.False(t, sent)
}
