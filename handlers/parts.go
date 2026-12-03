package handlers

import (
	"fmt"
	"strings"

	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/gocommon/uuids"
)

// PartID is the ID to give the part at the given index of a message, for providers which report status on parts we
// send but don't give them IDs of their own. Recorded as the part's external ID, it becomes the part's segment. They're
// fixed length so that they sort in part order.
func PartID(uuid models.MsgUUID, index int) string {
	return fmt.Sprintf("%s.%03d", uuid, index)
}

// ParsePartID returns the UUID of the message that a part ID reported by a provider belongs to. The UUID is all that's
// checked, so that IDs given to parts in other formats still resolve to their messages.
func ParsePartID(id string) (models.MsgUUID, error) {
	msgUUID, _, _ := strings.Cut(id, ".")
	if !uuids.Is(msgUUID) {
		return "", fmt.Errorf("part ID '%s' doesn't start with a message UUID", id)
	}
	return models.MsgUUID(msgUUID), nil
}
