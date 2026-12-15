package channels

import (
	"context"
	"errors"
	"net/http"

	"github.com/nyaruka/courier/v26/core/models"
)

// ReceiveFunc is how a handler receives an incoming request: it parses what the request contained into the
// given batch and returns. Writing that batch, answering the request and logging it are all the server's,
// which is what keeps every handler's incoming path the same shape.
//
// Returning an error answers the request as an error. Returning Ignore answers it as ignored, Unauthenticated
// as unauthorized, and Reply with the exact body the provider expects - which is what lets a route with one
// verification branch keep the rest of itself on this seam. A handler that parses its way to nothing just
// returns, and the empty batch says the same thing.
type ReceiveFunc func(context.Context, *models.Channel, *http.Request, *Received, *models.ChannelLog) error

// AddReceive adds a route served by a receive function. Routes that need to own their whole response - a
// verification handshake - use Add with a HandleFunc instead.
//
// The kind is what the route serves, and is where the batch starts out - so a route serving one purpose names
// it, and a route serving several registers ReceiveKindAny and narrows it with Received.As once it knows which it's
// dealing with. ReceiveKindAny isn't a placeholder: it's what a request that never got as far as being classified -
// one that failed to parse, or named an event we don't handle - is left as.
func (r *Routes) AddReceive(handler Handler, method string, action string, kind ReceiveKind, fn ReceiveFunc) {
	r.Add(handler, method, action, kind.LogType(), Receive(handler, kind, fn))
}

// Receive adapts a ReceiveFunc into a HandleFunc, for a route serving the given kind. AddReceive is how routes
// normally get this; it's exported for the rare route that wraps its handling in something else, like an auth
// check that has to refuse a request before anything is received.
//
// The lifecycle is two steps: write what the receive function parsed, then answer the request. They're
// separate because they always both happen - even a request that ends in a parse error keeps the good
// messages ahead of the failure, since a provider that batches several messages into one request won't send
// them again just because a later one was malformed.
func Receive(h Handler, kind ReceiveKind, fn ReceiveFunc) HandleFunc {
	return func(ctx context.Context, c *models.Channel, w http.ResponseWriter, r *http.Request, clog *models.ChannelLog) ([]Event, error) {
		// the batch starts out as whatever the route serves, which the handler can change once it knows what
		// it's actually dealing with
		in := NewReceived(c).As(kind)

		ferr := fn(ctx, c, r, in, clog)

		// whatever the handler worked out it was dealing with is what this gets logged as, however it turned
		// out - a request we understood and then ignored is still a request of that kind
		clog.Type = in.Kind().LogType()

		var results []WriteResult
		if in.Len() > 0 {
			var err error
			if results, err = WriteReceived(ctx, h.Runtime(), in, clog); err != nil {
				// a write failure is courier's problem rather than the request's, so it goes back to the
				// server to log and answer as an error - reporting whatever was written before the failure
				// so it isn't lost from our logging and stats
				return AcceptedEvents(results), err
			}
		}

		accepted := AcceptedEvents(results)
		return accepted, respond(ctx, h, w, r, in, results, accepted, ferr)
	}
}

// respond answers the request, now that everything it contained has been written. A failure in the request
// itself is answered here and logged at request level - it's the provider's problem, which is what separates
// it from a write failure, which Receive hands back to the server as courier's own.
func respond(ctx context.Context, h Handler, w http.ResponseWriter, r *http.Request, in *Received, results []WriteResult, accepted []Event, ferr error) error {
	c := in.Channel()

	if ferr != nil {
		var reply *RequestReply
		if errors.As(ferr, &reply) {
			return reply.Write(w)
		}
		var ignored *IgnoredRequest
		if errors.As(ferr, &ignored) {
			LogRequestIgnored(r, c, ignored.Details)
			return h.RespondIgnored(ctx, w, ignored.Details)
		}
		var unauthenticated *UnauthenticatedRequest
		if errors.As(ferr, &unauthenticated) {
			LogRequestError(r, c, unauthenticated.Err)
			return RespondData(w, http.StatusUnauthorized, "Unauthorized", []any{NewErrorData(unauthenticated.Err.Error())})
		}
		return RespondRequestError(ctx, h, w, r, c, ferr)
	}

	// a request we found nothing in is one we ignored, rather than one we handled emptily - which saves
	// every handler that can parse its way to nothing from checking for it
	if in.Len() == 0 {
		LogRequestIgnored(r, c, "ignoring request, nothing to handle")
		return h.RespondIgnored(ctx, w, "ignoring request, nothing to handle")
	}

	// which response a written batch gets comes from what the request is being handled as: a receive answers
	// as a receive, a status callback as a status. The shape a provider expects belongs to the endpoint it
	// called rather than to whatever the request happened to carry, which is why this reads the batch's
	// declared kind instead of inspecting its contents - a status callback that also stopped a contact still
	// answers as a status callback.
	switch in.Kind() {
	case ReceiveKindMsg:
		return h.RespondMsgs(ctx, w, c, eventsOf[*models.MsgIn](accepted))
	case ReceiveKindStatus:
		return h.RespondStatuses(ctx, w, c, eventsOf[*models.StatusUpdate](accepted))
	case ReceiveKindEvent:
		return RespondEvents(w, eventsOf[*models.ChannelEvent](accepted))
	default:
		return RespondReceived(w, results)
	}
}

// the events of type T among the given events
func eventsOf[T Event](events []Event) []T {
	matched := make([]T, 0, len(events))
	for _, e := range events {
		if t, ok := e.(T); ok {
			matched = append(matched, t)
		}
	}
	return matched
}
