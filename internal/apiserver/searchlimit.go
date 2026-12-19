package apiserver

import (
	"context"
	"net/http"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/apiserver/pkg/endpoints/request"

	"go.miloapis.com/activity/internal/metrics"
	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
)

const (
	// DefaultMaxConcurrentSearches bounds the pages of results held in memory.
	DefaultMaxConcurrentSearches = 6

	// DefaultMaxConcurrentSearchesPerUser leaves room for other users while one
	// user runs as many searches as they can.
	DefaultMaxConcurrentSearchesPerUser = 2

	searchRetryAfterSeconds = 5
)

// searchQueueTimeout is how long a search waits for a turn. It absorbs a
// client that sends a handful of short searches at once.
var searchQueueTimeout = 10 * time.Second

// searchLimiter bounds how many searches run at once, for each user and in
// total. A search keeps its turn until its response is written, because the
// page and its encoding stay in memory until then. Priority and fairness
// counts requests but not what they hold, and its default limits allow
// hundreds at once.
type searchLimiter struct {
	slots   chan struct{}
	perUser int
	timeout time.Duration

	mu    sync.Mutex
	users map[string]*userSlots
}

type userSlots struct {
	slots chan struct{}
	refs  int
}

func newSearchLimiter(total, perUser int) *searchLimiter {
	if total <= 0 {
		total = DefaultMaxConcurrentSearches
	}
	if perUser <= 0 {
		perUser = DefaultMaxConcurrentSearchesPerUser
	}
	return &searchLimiter{
		slots:   make(chan struct{}, total),
		perUser: perUser,
		timeout: searchQueueTimeout,
		users:   map[string]*userSlots{},
	}
}

// acquire waits for a turn. The user's own limit comes first, so one user's
// waiting searches never queue ahead of another's. It returns the limit that
// was reached if there was no turn in time.
func (l *searchLimiter) acquire(ctx context.Context, user string) (release func(), reached string) {
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()

	own := l.join(user)
	select {
	case own.slots <- struct{}{}:
	case <-ctx.Done():
		l.leave(user, own)
		return nil, "user"
	}
	select {
	case l.slots <- struct{}{}:
	case <-ctx.Done():
		<-own.slots
		l.leave(user, own)
		return nil, "server"
	}
	metrics.SearchesInFlight.Inc()
	return func() {
		metrics.SearchesInFlight.Dec()
		<-l.slots
		<-own.slots
		l.leave(user, own)
	}, ""
}

func (l *searchLimiter) join(user string) *userSlots {
	l.mu.Lock()
	defer l.mu.Unlock()
	own, ok := l.users[user]
	if !ok {
		own = &userSlots{slots: make(chan struct{}, l.perUser)}
		l.users[user] = own
	}
	own.refs++
	return own
}

func (l *searchLimiter) leave(user string, own *userSlots) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if own.refs--; own.refs == 0 {
		delete(l.users, user)
	}
}

// wrap limits the searches that reach next. Other requests pass through.
func (l *searchLimiter) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()
		info, ok := request.RequestInfoFrom(ctx)
		if !ok || !isSearch(info) {
			next.ServeHTTP(w, req)
			return
		}
		var name string
		if user, ok := request.UserFrom(ctx); ok {
			name = user.GetName()
		}

		release, reached := l.acquire(ctx, name)
		if release == nil {
			metrics.SearchesRejectedTotal.WithLabelValues(reached).Inc()
			message := "Too many searches are running on this server. Try again in a few seconds."
			if reached == "user" {
				message = "You already have as many searches running as one user can. Wait for one to finish, then try again."
			}
			responsewriters.ErrorNegotiated(apierrors.NewTooManyRequests(message, searchRetryAfterSeconds),
				Codecs, schema.GroupVersion{Group: info.APIGroup, Version: info.APIVersion}, w, req)
			return
		}
		defer release()
		next.ServeHTTP(w, req)
	})
}

var searchQueries = sets.New("auditlogqueries", "activityqueries", "eventqueries", "policypreviews")

// isSearch reports whether a request returns a page of stored records. Facet
// queries return only a few short values, and watches hold one event at a time.
func isSearch(info *request.RequestInfo) bool {
	if !info.IsResourceRequest || info.Subresource != "" {
		return false
	}
	switch info.APIGroup {
	case v1alpha1.GroupName:
		return info.Verb == "create" && searchQueries.Has(info.Resource) ||
			info.Verb == "list" && info.Resource == "activities"
	case "", "events.k8s.io":
		return info.Verb == "list" && info.Resource == "events"
	}
	return false
}
