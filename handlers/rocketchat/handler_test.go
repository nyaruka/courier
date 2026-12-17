package rocketchat

import (
	"testing"

	"github.com/nyaruka/courier/v26/core/models"
	. "github.com/nyaruka/courier/v26/handlers/handlertest"
	"github.com/nyaruka/courier/v26/test"
	"github.com/nyaruka/gocommon/urns"
)

var testChannel = test.NewMockChannel("8eb23e93-5ecb-45ba-b726-3b064e0c568c", "RC", "1234", "",
	[]string{urns.RocketChat.Prefix},
	map[string]any{
		models.ConfigBaseURL: "https://my.rocket.chat/api/apps/public/684202ed-1461-4983-9ea7-fde74b15026c",
		models.ConfigSecret:  "123456789",
		configBotUsername:    "rocket.cat",
	},
)

// a channel with no secret, which no request can authenticate against
var noSecretChannel = test.NewMockChannel("4a2d7a1f-5c4e-4c8b-9a3d-2f1e0b6c7d8e", "RC", "1234", "",
	[]string{urns.RocketChat.Prefix},
	map[string]any{
		models.ConfigBaseURL: "https://my.rocket.chat/api/apps/public/684202ed-1461-4983-9ea7-fde74b15026c",
		configBotUsername:    "rocket.cat",
	},
)

func TestIncoming(t *testing.T) {
	RunIncomingTests(t, []*models.Channel{testChannel, noSecretChannel}, newHandler, "testdata/incoming.json", nil)
}

func TestOutgoing(t *testing.T) {
	RunOutgoingTests(t, testChannel, newHandler, "testdata/outgoing.json", &OutgoingOptions{CheckRedacted: []string{"123456789"}})
}
