package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// fakeEventsAPIServer serves Events the way the real API server does for the
// watch semantics this agent depends on: a list reports the collection's
// resourceVersion, a watch with no resourceVersion first sends a synthetic
// ADDED for every stored object, and a watch from a resourceVersion sends
// only newer objects. Each watch ends after its initial batch for the first
// `closeAfter` connections, the way the server times watches out, so the
// RetryWatcher has to reconnect.
type fakeEventsAPIServer struct {
	mu         sync.Mutex
	listRV     string
	stored     []*corev1.Event
	closeAfter int
	watchRVs   []string
}

func (s *fakeEventsAPIServer) install(clientset *fake.Clientset) {
	clientset.PrependReactor("list", "events", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.EventList{ListMeta: metav1.ListMeta{ResourceVersion: s.listRV}}, nil
	})
	clientset.PrependWatchReactor("events", func(action k8stesting.Action) (bool, watch.Interface, error) {
		rv := action.(k8stesting.WatchActionImpl).GetWatchRestrictions().ResourceVersion

		s.mu.Lock()
		s.watchRVs = append(s.watchRVs, rv)
		connection := len(s.watchRVs)
		s.mu.Unlock()

		w := watch.NewFakeWithChanSize(len(s.stored), false)
		for _, event := range s.stored {
			if rv == "" || resourceVersionNewer(event.ResourceVersion, rv) {
				w.Add(event)
			}
		}
		if connection <= s.closeAfter {
			w.Stop()
		}
		return true, w, nil
	})
}

func (s *fakeEventsAPIServer) connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.watchRVs)
}

func resourceVersionNewer(eventRV, sinceRV string) bool {
	if len(eventRV) != len(sinceRV) {
		return len(eventRV) > len(sinceRV)
	}
	return eventRV > sinceRV
}

func TestWatchEventsInNamespaceReportsEachEventOnceAcrossReconnects(t *testing.T) {
	now := time.Now()
	server := &fakeEventsAPIServer{
		listRV: "9",
		stored: []*corev1.Event{{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "pod-a.warning",
				Namespace:       "default",
				ResourceVersion: "10",
			},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "pod-a", Namespace: "default"},
			Reason:         "FailedMount",
			Message:        "MountVolume.SetUp failed",
			Type:           corev1.EventTypeWarning,
			LastTimestamp:  metav1.NewTime(now.Add(time.Minute)),
		}},
		closeAfter: 2,
	}
	clientset := fake.NewSimpleClientset()
	server.install(clientset)

	transport := &TransportMock{}
	client, err := sentry.NewClient(sentry.ClientOptions{
		Transport:    transport,
		Integrations: func([]sentry.Integration) []sentry.Integration { return []sentry.Integration{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = sentry.SetHubOnContext(ctx, sentry.NewHub(client, sentry.NewScope()))
	ctx = setClientsetOnContext(ctx, clientset)

	done := make(chan error, 1)
	go func() { done <- watchEventsInNamespace(ctx, "default", now) }()

	// The third connection is the one left open: by then the watcher has
	// reconnected twice and handled everything each connection sent.
	deadline := time.After(10 * time.Second)
	for server.connections() < 3 {
		select {
		case <-deadline:
			t.Fatalf("watcher made %d connections, want 3", server.connections())
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if got := len(transport.Events()); got != 1 {
		t.Errorf("captured %d Sentry events for one Kubernetes event, want 1 (watch resourceVersions: %q)", got, server.watchRVs)
	}
}
