package apiserver

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	apiopenapi "k8s.io/apiserver/pkg/endpoints/openapi"
	"k8s.io/apiserver/pkg/registry/rest"
	genericapiserver "k8s.io/apiserver/pkg/server"
	restclient "k8s.io/client-go/rest"
	basecompatibility "k8s.io/component-base/compatibility"

	"go.miloapis.com/activity/pkg/apis/activity/v1alpha1"
	"go.miloapis.com/activity/pkg/generated/openapi"
)

// blockingQueries holds each search named "slow" until it is released.
type blockingQueries struct {
	started, release chan struct{}
}

func (*blockingQueries) New() runtime.Object     { return &v1alpha1.AuditLogQuery{} }
func (*blockingQueries) Destroy()                {}
func (*blockingQueries) NamespaceScoped() bool   { return false }
func (*blockingQueries) GetSingularName() string { return "auditlogquery" }
func (q *blockingQueries) Create(_ context.Context, obj runtime.Object, _ rest.ValidateObjectFunc, _ *metav1.CreateOptions) (runtime.Object, error) {
	if obj.(*v1alpha1.AuditLogQuery).Name == "slow" {
		q.started <- struct{}{}
		<-q.release
	}
	return obj, nil
}

// newSearchTestServer serves audit log queries through the handler chain that
// Config.Complete sets up, for the user named in the X-User header.
func newSearchTestServer(t *testing.T, queries rest.Storage, total, perUser int) http.Handler {
	t.Helper()
	handler, _ := newSearchTestServerOn(t, nil, queries, total, perUser)
	return handler
}

// newSearchTestServerOn also returns the listener the server would serve on.
func newSearchTestServerOn(t *testing.T, listener net.Listener, queries rest.Storage, total, perUser int) (http.Handler, net.Listener) {
	t.Helper()
	config := genericapiserver.NewRecommendedConfig(Codecs)
	config.EffectiveVersion = basecompatibility.NewEffectiveVersionFromString("1.34", "", "")
	config.ExternalAddress = "127.0.0.1:443"
	config.LoopbackClientConfig = &restclient.Config{}
	config.OpenAPIV3Config = genericapiserver.DefaultOpenAPIV3Config(openapi.GetOpenAPIDefinitionsWithUnstructured, apiopenapi.NewDefinitionNamer(Scheme))
	config.Authentication.Authenticator = authenticator.RequestFunc(func(req *http.Request) (*authenticator.Response, bool, error) {
		return &authenticator.Response{User: &user.DefaultInfo{Name: req.Header.Get("X-User")}}, true, nil
	})
	config.Authorization.Authorizer = authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
		return authorizer.DecisionAllow, "", nil
	})

	config.SecureServing = &genericapiserver.SecureServingInfo{Listener: listener}

	completed := (&Config{GenericConfig: config, ExtraConfig: ExtraConfig{
		MaxConcurrentSearches: total, MaxConcurrentSearchesPerUser: perUser,
	}}).Complete()
	server, err := completed.GenericConfig.New("activity-apiserver-test", genericapiserver.NewEmptyDelegate())
	require.NoError(t, err)
	group := genericapiserver.NewDefaultAPIGroupInfo(v1alpha1.GroupName, Scheme, metav1.ParameterCodec, Codecs)
	group.VersionedResourcesStorageMap["v1alpha1"] = map[string]rest.Storage{"auditlogqueries": queries}
	require.NoError(t, server.InstallAPIGroup(&group))
	return server.Handler, config.SecureServing.Listener
}

func search(ctx context.Context, handler http.Handler, userName, queryName string) *httptest.ResponseRecorder {
	body := `{"apiVersion":"activity.miloapis.com/v1alpha1","kind":"AuditLogQuery","metadata":{"name":"` + queryName + `"}}`
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/apis/activity.miloapis.com/v1alpha1/auditlogqueries", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User", userName)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

func TestSearchesAreLimited(t *testing.T) {
	queueTimeout := searchQueueTimeout
	searchQueueTimeout = 100 * time.Millisecond
	t.Cleanup(func() { searchQueueTimeout = queueTimeout })

	queries := &blockingQueries{started: make(chan struct{}), release: make(chan struct{})}
	handler := newSearchTestServer(t, queries, 3, 2)
	ctx := context.Background()
	done := make(chan int, 3)
	start := func(userName string) {
		go func() { done <- search(ctx, handler, userName, "slow").Code }()
		select {
		case <-queries.started:
		case <-time.After(5 * time.Second):
			t.Fatalf("a search by %s did not start", userName)
		}
	}

	start("alice")
	start("alice")

	response := search(ctx, handler, "alice", "quick")
	require.Equal(t, http.StatusTooManyRequests, response.Code, response.Body.String())
	require.NotEmpty(t, response.Header().Get("Retry-After"))
	require.Contains(t, response.Body.String(), "You already have")

	require.Equal(t, http.StatusCreated, search(ctx, handler, "bob", "quick").Code, "another user is served")

	start("bob")
	response = search(ctx, handler, "carol", "quick")
	require.Equal(t, http.StatusTooManyRequests, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "on this server")

	discovery := httptest.NewRecorder()
	handler.ServeHTTP(discovery, httptest.NewRequest(http.MethodGet, "/apis/activity.miloapis.com/v1alpha1", nil))
	require.Equal(t, http.StatusOK, discovery.Code, "other requests are not limited")

	close(queries.release)
	for range 3 {
		require.Equal(t, http.StatusCreated, <-done)
	}
	require.Equal(t, http.StatusCreated, search(ctx, handler, "alice", "quick").Code, "a finished search gives up its turn")
}

func TestSearchLimiterForgetsIdleUsers(t *testing.T) {
	limiter := newSearchLimiter(2, 1)
	limiter.timeout = 10 * time.Millisecond
	release, _ := limiter.acquire(context.Background(), "alice")
	require.NotNil(t, release)
	refused, reached := limiter.acquire(context.Background(), "alice")
	require.Nil(t, refused)
	require.Equal(t, "user", reached)
	release()
	require.Empty(t, limiter.users)
	require.Empty(t, limiter.slots)
}
