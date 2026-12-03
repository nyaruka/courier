package handlers_test

import (
	"testing"

	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/handlers"
	"github.com/stretchr/testify/assert"
)

func TestPartIDs(t *testing.T) {
	msgUUID := models.MsgUUID("019a0719-ac96-7eb9-a837-cac215164834")

	assert.Equal(t, "019a0719-ac96-7eb9-a837-cac215164834.000", handlers.PartID(msgUUID, 0))
	assert.Equal(t, "019a0719-ac96-7eb9-a837-cac215164834.001", handlers.PartID(msgUUID, 1))
	assert.Equal(t, "019a0719-ac96-7eb9-a837-cac215164834.012", handlers.PartID(msgUUID, 12))
	assert.Equal(t, "019a0719-ac96-7eb9-a837-cac215164834.499", handlers.PartID(msgUUID, 499))

	for _, id := range []string{
		"019a0719-ac96-7eb9-a837-cac215164834.000",
		"019a0719-ac96-7eb9-a837-cac215164834.012",
		"019a0719-ac96-7eb9-a837-cac215164834",   // single part, old format
		"019a0719-ac96-7eb9-a837-cac215164834.2", // later part, old format
	} {
		actual, err := handlers.ParsePartID(id)
		assert.NoError(t, err, "unexpected error for %s", id)
		assert.Equal(t, msgUUID, actual, "msg UUID mismatch for %s", id)
	}

	for _, id := range []string{"", "abc", "abc.00", ".00"} {
		_, err := handlers.ParsePartID(id)
		assert.Error(t, err, "expected error for %s", id)
	}
}
