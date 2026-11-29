/*
Copyright (c) Richard Kojedzinszky <richard@kojedz.in>
All rights reserved.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions
are met:
 1. Redistributions of source code must retain the above copyright
    notice, this list of conditions and the following disclaimer.
 2. Redistributions in binary form must reproduce the above copyright
    notice, this list of conditions and the following disclaimer in the
    documentation and/or other materials provided with the distribution.
 3. Neither the name of the University nor the names of its contributors
    may be used to endorse or promote products derived from this software
    without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE REGENTS AND CONTRIBUTORS “AS IS” AND
ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE
ARE DISCLAIMED.  IN NO EVENT SHALL THE REGENTS OR CONTRIBUTORS BE LIABLE
FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL
DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS
OR SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS INTERRUPTION)
HOWEVER CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT
LIABILITY, OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY
OUT OF THE USE OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF
SUCH DAMAGE.
*/

package kubernetes

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func endpointSlice(name, service string, addressType discoveryv1.AddressType, endpoints ...discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
	return endpointSliceIn("mail", name, service, addressType, endpoints...)
}

func endpointSliceIn(namespace, name, service string, addressType discoveryv1.AddressType, endpoints ...discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				discoveryv1.LabelServiceName: service,
			},
		},
		AddressType: addressType,
		Endpoints:   endpoints,
	}
}

func endpoint(address string, ready *bool) discoveryv1.Endpoint {
	return discoveryv1.Endpoint{
		Addresses:  []string{address},
		Conditions: discoveryv1.EndpointConditions{Ready: ready},
	}
}

func boolPtr(value bool) *bool {
	return &value
}

func newMonitor(t *testing.T, slices ...*discoveryv1.EndpointSlice) *serviceMonitor {
	t.Helper()

	p, err := New(fake.NewClientset(), "mail", "dovecot")
	if err != nil {
		t.Fatal(err)
	}

	monitor := p.(*serviceMonitor)

	for _, slice := range slices {
		if err := monitor.informer.GetStore().Add(slice); err != nil {
			t.Fatal(err)
		}
	}

	monitor.rebuild()

	return monitor
}

func snapshot(monitor *serviceMonitor) []string {
	monitor.lock.RLock()
	defer monitor.lock.RUnlock()

	return append([]string(nil), monitor.backendslist...)
}

func TestBackends(t *testing.T) {
	tests := []struct {
		name   string
		slices []*discoveryv1.EndpointSlice
		want   []string
	}{
		{
			name: "ready conditions",
			slices: []*discoveryv1.EndpointSlice{
				endpointSlice("ready", "dovecot", discoveryv1.AddressTypeIPv4,
					endpoint("10.0.0.1", nil),
					endpoint("10.0.0.2", boolPtr(true)),
					endpoint("10.0.0.3", boolPtr(false)),
				),
			},
			want: []string{"10.0.0.1", "10.0.0.2"},
		},
		{
			name: "deduplicates addresses across slices",
			slices: []*discoveryv1.EndpointSlice{
				endpointSlice("one", "dovecot", discoveryv1.AddressTypeIPv4,
					endpoint("10.0.0.1", nil),
				),
				endpointSlice("two", "dovecot", discoveryv1.AddressTypeIPv4,
					endpoint("10.0.0.1", nil),
					endpoint("10.0.0.2", nil),
				),
			},
			want: []string{"10.0.0.1", "10.0.0.2"},
		},
		{
			name: "ignores other services",
			slices: []*discoveryv1.EndpointSlice{
				endpointSlice("other", "elsewhere", discoveryv1.AddressTypeIPv4,
					endpoint("10.0.0.9", nil),
				),
				endpointSlice("ours", "dovecot", discoveryv1.AddressTypeIPv4,
					endpoint("10.0.0.1", nil),
				),
			},
			want: []string{"10.0.0.1"},
		},
		{
			name: "ignores other namespaces",
			slices: []*discoveryv1.EndpointSlice{
				endpointSliceIn("other", "foreign", "dovecot", discoveryv1.AddressTypeIPv4,
					endpoint("10.0.0.9", nil),
				),
				endpointSlice("ours", "dovecot", discoveryv1.AddressTypeIPv4,
					endpoint("10.0.0.1", nil),
				),
			},
			want: []string{"10.0.0.1"},
		},
		{
			name: "address types",
			slices: []*discoveryv1.EndpointSlice{
				endpointSlice("ipv4", "dovecot", discoveryv1.AddressTypeIPv4,
					endpoint("10.0.0.1", nil),
				),
				endpointSlice("ipv6", "dovecot", discoveryv1.AddressTypeIPv6,
					endpoint("fd00::1", nil),
				),
				endpointSlice("fqdn", "dovecot", discoveryv1.AddressTypeFQDN,
					endpoint("backend.example.com", nil),
				),
			},
			want: []string{"10.0.0.1", "fd00::1"},
		},
		{
			name: "no endpoints",
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			monitor := newMonitor(t, tt.slices...)

			got := snapshot(monitor)
			slices.Sort(got)

			if !slices.Equal(got, tt.want) {
				t.Fatalf("backends() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetBackendWithoutBackends(t *testing.T) {
	monitor := newMonitor(t)

	if backend, err := monitor.GetBackend(context.Background()); err == nil {
		t.Fatalf("GetBackend() = %q, nil; want an error", backend)
	}
}

func TestInformer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	initial := endpointSlice("initial", "dovecot", discoveryv1.AddressTypeIPv4,
		endpoint("10.0.0.1", nil))

	client := fake.NewClientset(initial)

	type request struct {
		namespace string
		selector  string
	}

	var (
		lock     sync.Mutex
		requests = make(map[string]request)
	)

	client.PrependReactor("list", "endpointslices", func(action k8stesting.Action) (bool, runtime.Object, error) {
		lock.Lock()
		requests["list"] = request{
			namespace: action.GetNamespace(),
			selector:  action.(k8stesting.ListAction).GetListRestrictions().Labels.String(),
		}
		lock.Unlock()

		return false, nil, nil
	})

	client.PrependWatchReactor("endpointslices", func(action k8stesting.Action) (bool, watch.Interface, error) {
		lock.Lock()
		requests["watch"] = request{
			namespace: action.GetNamespace(),
			selector:  action.(k8stesting.WatchAction).GetWatchRestrictions().Labels.String(),
		}
		lock.Unlock()

		return false, nil, nil
	})

	p, err := New(client, "mail", "dovecot")
	if err != nil {
		t.Fatal(err)
	}

	monitor := p.(*serviceMonitor)

	go monitor.Run(ctx)

	if !cache.WaitForCacheSync(ctx.Done(), monitor.informer.HasSynced, monitor.registration.HasSynced) {
		t.Fatal("timed out waiting for the informer cache to sync")
	}

	// The watch is started after the initial list, so it may not have been
	// issued yet when the cache has synced.
	err = wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		lock.Lock()
		defer lock.Unlock()

		return len(requests) == 2, nil
	})
	if err != nil {
		t.Fatalf("timed out waiting for list and watch requests: %v", err)
	}

	wantSelector := labels.Set{discoveryv1.LabelServiceName: "dovecot"}.AsSelector().String()

	for _, verb := range []string{"list", "watch"} {
		lock.Lock()
		got := requests[verb]
		lock.Unlock()

		if got.namespace != "mail" {
			t.Fatalf("%s namespace = %q, want %q", verb, got.namespace, "mail")
		}

		if got.selector != wantSelector {
			t.Fatalf("%s selector = %q, want %q", verb, got.selector, wantSelector)
		}
	}

	waitForBackends(t, ctx, monitor, []string{"10.0.0.1"})

	if alive, err := monitor.IsBackendAlive(ctx, "10.0.0.1"); err != nil || !alive {
		t.Fatalf("IsBackendAlive(10.0.0.1) = %v, %v; want true, nil", alive, err)
	}

	if alive, err := monitor.IsBackendAlive(ctx, "10.0.0.2"); err != nil || alive {
		t.Fatalf("IsBackendAlive(10.0.0.2) = %v, %v; want false, nil", alive, err)
	}

	// Adding a slice makes its address available.
	second := endpointSlice("second", "dovecot", discoveryv1.AddressTypeIPv4,
		endpoint("10.0.0.2", nil))

	if _, err := client.DiscoveryV1().EndpointSlices("mail").Create(ctx, second, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	waitForBackends(t, ctx, monitor, []string{"10.0.0.1", "10.0.0.2"})

	// Marking an endpoint not ready removes it.
	initial = initial.DeepCopy()
	initial.Endpoints[0].Conditions.Ready = boolPtr(false)

	if _, err := client.DiscoveryV1().EndpointSlices("mail").Update(ctx, initial, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	waitForBackends(t, ctx, monitor, []string{"10.0.0.2"})

	// Slices not labeled for the service are ignored. This is exercised through
	// the watch path, which the fake client does not filter.
	other := endpointSlice("other", "elsewhere", discoveryv1.AddressTypeIPv4,
		endpoint("10.0.0.3", nil))

	if _, err := client.DiscoveryV1().EndpointSlices("mail").Create(ctx, other, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Deleting the last valid slice leaves the pool empty. If the wrongly
	// labeled slice had been accepted, this would never converge.
	if err := client.DiscoveryV1().EndpointSlices("mail").Delete(ctx, "second", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	waitForBackends(t, ctx, monitor, nil)
}

func waitForBackends(t *testing.T, ctx context.Context, monitor *serviceMonitor, want []string) {
	t.Helper()

	err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		got := snapshot(monitor)
		slices.Sort(got)

		return slices.Equal(got, want), nil
	})
	if err != nil {
		got := snapshot(monitor)
		slices.Sort(got)

		t.Fatalf("backends did not become %v: %v (last seen: %v)", want, err, got)
	}
}
