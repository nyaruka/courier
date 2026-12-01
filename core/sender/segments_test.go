package sender_test

import (
	"testing"

	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/gocommon/dbutil/assertdb"
	"github.com/nyaruka/gocommon/httpx"
)

func TestSentSegments(t *testing.T) {
	sent := func() *httpx.MockResponse {
		return httpx.NewMockResponse(200, map[string]string{"X-Ids": "p1,p2"}, []byte(`sent`))
	}

	tcs := []struct {
		name     string
		config   map[string]any
		segments map[string]any
	}{
		{name: "reporting", config: map[string]any{}, segments: map[string]any{"p1": "W", "p2": "W"}},
		{name: "not reporting", config: map[string]any{"reports_status": false}, segments: map[string]any{}},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			rt := newRequeueTestWithConfig(t, httpx.WithMocks(nil, map[string][]*httpx.MockResponse{"http://mock.com/send": {sent()}}), tc.config)

			uuid := rt.queue(nil)
			rt.assertStatus(uuid, models.MsgStatusWired, 0)

			// the msg keeps its first part's external ID either way, but only gets segments if its provider reports on them
			assertdb.Query(t, rt.rt.DB, `SELECT external_identifier FROM msgs_msg WHERE uuid = $1`, uuid).Returns("p1")
			assertdb.Query(t, rt.rt.DB, `SELECT external_identifier, status FROM msgs_msgsegment`).Map(tc.segments)
		})
	}
}
