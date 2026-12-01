package sender_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/gocommon/dbutil/assertdb"
	"github.com/nyaruka/gocommon/httpx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSentSegments(t *testing.T) {
	sent := func() *httpx.MockResponse {
		return httpx.NewMockResponse(200, map[string]string{"X-Ids": "p1,p2"}, []byte(`sent`))
	}

	tcs := []struct {
		name     string
		config   map[string]any
		segments map[string]any
		cached   []string
	}{
		{
			name:     "reporting",
			config:   map[string]any{},
			segments: map[string]any{"p1": "W", "p2": "W"},
			cached:   []string{"p1", "p2"},
		},
		{
			name:     "not reporting",
			config:   map[string]any{"reports_status": false},
			segments: map[string]any{},
			cached:   []string{},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			rt := newRequeueTestWithConfig(t, httpx.WithMocks(nil, map[string][]*httpx.MockResponse{"http://mock.com/send": {sent()}}), tc.config)

			uuid := rt.queue(nil)
			rt.assertStatus(uuid, models.MsgStatusWired, 0)

			// the external IDs never go on the msg, and only become segments if its provider reports on them
			assertdb.Query(t, rt.rt.DB, `SELECT external_identifier FROM msgs_msg WHERE uuid = $1`, uuid).Returns("")
			assertdb.Query(t, rt.rt.DB, `SELECT external_identifier, status FROM msgs_msgsegment`).Map(tc.segments)

			// nor are they cached for resolving reports which overtake the segments
			vc := rt.rt.VK.Get()
			defer vc.Close()
			keys, err := redis.Strings(vc.Do("KEYS", "{sent-external-ids}:*"))
			require.NoError(t, err)
			cached := []string{}
			for _, key := range keys {
				fields, err := redis.Strings(vc.Do("HKEYS", key))
				require.NoError(t, err)
				cached = append(cached, fields...)
			}
			expected := make([]string, len(tc.cached))
			for i, id := range tc.cached {
				expected[i] = fmt.Sprintf("%d|%s", rt.channel.ID(), id)
			}
			assert.ElementsMatch(t, expected, cached)

			// a report on one of its parts is only recorded if the provider reports on them
			clog := models.NewChannelLog(models.ChannelLogTypeMsgStatus, rt.channel, nil, nil)
			require.NoError(t, models.WriteStatusUpdate(rt.ctx, rt.rt, models.NewStatusUpdateByExternalID(rt.channel, "p1", models.MsgStatusDelivered, clog)))

			if len(tc.segments) > 0 {
				assert.Eventually(t, func() bool {
					var status string
					rt.rt.DB.Get(&status, `SELECT status FROM msgs_msgsegment WHERE external_identifier = 'p1'`)
					return status == "D"
				}, 5*time.Second, 100*time.Millisecond)
			} else {
				assert.Never(t, func() bool {
					var count int
					rt.rt.DB.Get(&count, `SELECT count(*) FROM msgs_msgsegment`)
					return count > 0
				}, 2*time.Second, 100*time.Millisecond)
			}
			// either way the msg is still wired, waiting on its other part or never told
			rt.assertStatus(uuid, models.MsgStatusWired, 0)
		})
	}
}
