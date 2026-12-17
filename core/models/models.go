package models

import (
	"context"
	"fmt"
	"path"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/gocommon/cache"
	"github.com/nyaruka/gocommon/queues"
	"github.com/nyaruka/gocommon/spools"
	"github.com/nyaruka/gocommon/syncx"
	"github.com/nyaruka/vkutil"
)

const (
	// our timeout for looking up channels and contacts
	fetchTimeout = time.Second * 20

	// how long we cache an org's contact count for when enforcing its contact limit
	contactCountTTL = time.Second * 10
)

// state used by the read and write paths, initialized by Start
var (
	systemUserID UserID

	channelsByUUID *cache.Local[ChannelUUID, *Channel]
	channelsByAddr *cache.Local[ChannelAddress, *Channel]

	// users by id, for attributing the messages they send on channels that show the sender (e.g. webchat)
	usersByID *cache.Local[UserID, *User]

	// contact counts by org, only consulted when creating a contact in an org with a contact limit
	contactCounts *cache.Local[OrgID, *atomic.Int64]

	// spools of items which couldn't be written to the database and will be retried later
	msgSpool    *spools.Spool[*MsgIn]
	statusSpool *spools.Spool[*StatusUpdate]
	eventSpool  *spools.Spool[*ChannelEvent]

	statusWriter *StatusWriter
	writerWG     *sync.WaitGroup
)

// MsgQueue is the queue of outgoing messages waiting to be sent
var MsgQueue = queues.NewMsgsV2("msgs")

// valkey backed trackers which hold no local state
var (
	mediaCache   = vkutil.NewIntervalHash("media-lookups", time.Hour*24, 2)
	mediaMutexes = syncx.NewHashMutex(8)

	// tracking of recent messages received to avoid creating duplicates
	receivedExternalIDs = vkutil.NewIntervalHash("seen-external-ids", time.Hour*24, 2) // using external id, 24 - 48 hours
	receivedMsgs        = vkutil.NewIntervalHash("seen-msgs", time.Second*2, 2)        // using content hash, 2 - 4 seconds

	// tracking of sent message ids to avoid dupe sends
	sentMsgs = vkutil.NewIntervalSet("sent-msgs", time.Hour, 2) // using msg UUID, 1 - 2 hours

	// tracking of external ids of messages we've sent in case we need one before its status update has been written
	sentExternalIDs = vkutil.NewIntervalHash("sent-external-ids", time.Hour, 2) // 1 - 2 hours
)

// Start creates and starts the channel caches, spools and batched writers used by the read and write paths. It
// stops anything a previous Start left running, so that tests - which start the layer once per package but can
// do so repeatedly within a process - don't leak the goroutines and connections of the previous one, or leave two
// spools flushing the same directory.
func Start(rt *runtime.Runtime) error {
	Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var err error

	// store the system user id
	systemUserID, err = GetSystemUserID(ctx, rt.DB)
	if err != nil {
		return fmt.Errorf("error looking up system user: %w", err)
	}

	// create and start channel caches... the UUID cache also holds absence (see loadChannelByUUID) and its
	// keys come from callback URLs, so it's bounded to stop a flood of unknown UUIDs growing it without limit.
	// The address cache only ever holds channels that exist, so it's bounded by the channels themselves.
	channelsByUUID = cache.NewLocal(func(ctx context.Context, uuid ChannelUUID) (*Channel, error) {
		return loadChannelByUUID(ctx, rt, uuid)
	}, time.Minute, 10_000)
	channelsByUUID.Start()
	channelsByAddr = cache.NewLocal(func(ctx context.Context, addr ChannelAddress) (*Channel, error) {
		return loadChannelByAddress(ctx, rt, addr)
	}, time.Minute, 0)
	channelsByAddr.Start()

	// users change rarely and there are few of them, so a short TTL keeps a renamed user or new avatar from
	// showing stale for long without putting a query on the database for every message they send
	usersByID = cache.NewLocal(func(ctx context.Context, id UserID) (*User, error) {
		return loadUser(ctx, rt, id)
	}, time.Minute, 10_000)
	usersByID.Start()

	// contact counts are read from the squashed group counts rather than counted live, and cached briefly per org
	// so that a burst of new contacts doesn't put a query on the database for each one. That makes the count
	// approximate at the boundary of a limit by up to the TTL, which is fine for enforcing a ceiling.
	contactCounts = cache.NewLocal(func(ctx context.Context, orgID OrgID) (*atomic.Int64, error) {
		count, err := getOrgContactCount(ctx, rt, orgID)
		if err != nil {
			return nil, err
		}
		c := &atomic.Int64{}
		c.Store(int64(count))
		return c, nil
	}, contactCountTTL, 0)
	contactCounts.Start()

	// create our spools and start their background flushing - their Start fails if a spool directory isn't
	// writable so a misconfigured spool volume can't silently drop items during database outages
	msgSpool = spools.New(path.Join(rt.Config.SpoolDir, "msgs"), 30*time.Second, spools.MarshalJSON, spools.UnmarshalJSON,
		func(ctx context.Context, batch []*MsgIn) ([]*MsgIn, error) { return flushMsgs(ctx, rt, batch) },
	)
	statusSpool = spools.New(path.Join(rt.Config.SpoolDir, "statuses"), 30*time.Second, spools.MarshalJSON, spools.UnmarshalJSON,
		func(ctx context.Context, batch []*StatusUpdate) ([]*StatusUpdate, error) {
			return flushStatuses(ctx, rt, batch)
		},
	)
	eventSpool = spools.New(path.Join(rt.Config.SpoolDir, "events"), 30*time.Second, spools.MarshalJSON, spools.UnmarshalJSON,
		func(ctx context.Context, batch []*ChannelEvent) ([]*ChannelEvent, error) {
			return flushEvents(ctx, rt, batch)
		},
	)
	if err := msgSpool.Start(); err != nil {
		return err
	}
	if err := statusSpool.Start(); err != nil {
		return err
	}
	if err := eventSpool.Start(); err != nil {
		return err
	}

	// create our batched status writer and start it
	writerWG = &sync.WaitGroup{}
	statusWriter = NewStatusWriter(rt)
	statusWriter.Start(writerWG)

	return nil
}

// Stop stops the channel caches, spools and batched writers. Each piece is only stopped if it was started, so this
// is safe to call twice, or after a Start that failed partway through.
func Stop() {
	// stop our batched status writer and wait for it to flush fully
	if statusWriter != nil {
		statusWriter.Stop()
		writerWG.Wait()
		statusWriter = nil
	}

	// stop our spools' background flushing (after the status writer since its failures are spooled)
	if msgSpool != nil {
		msgSpool.Stop()
		msgSpool = nil
	}
	if statusSpool != nil {
		statusSpool.Stop()
		statusSpool = nil
	}
	if eventSpool != nil {
		eventSpool.Stop()
		eventSpool = nil
	}

	// stop our caches last as the spools' flushes look up channels
	if channelsByUUID != nil {
		channelsByUUID.Stop()
		channelsByUUID = nil
	}
	if channelsByAddr != nil {
		channelsByAddr.Stop()
		channelsByAddr = nil
	}
	if usersByID != nil {
		usersByID.Stop()
		usersByID = nil
	}
	if contactCounts != nil {
		contactCounts.Stop()
		contactCounts = nil
	}
}

// SpoolSizes returns the number of items in the msg, status and event spools
func SpoolSizes() (int, int, int) {
	if msgSpool == nil || statusSpool == nil || eventSpool == nil {
		return 0, 0, 0
	}
	return msgSpool.Size(), statusSpool.Size(), eventSpool.Size()
}
