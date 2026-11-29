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
	"errors"
	"log"
	"math/rand"
	"sync"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	discoveryinformers "k8s.io/client-go/informers/discovery/v1"
	"k8s.io/client-go/kubernetes"
	discoverylisters "k8s.io/client-go/listers/discovery/v1"
	"k8s.io/client-go/tools/cache"

	"go-dovecot-director/pkg/pool"
)

var (
	errNoAvailableBackends = errors.New("no backends are available")
)

func New(client kubernetes.Interface, namespace, service string) (pool.Pool, error) {
	factory := informers.NewSharedInformerFactoryWithOptions(client, 0,
		informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.LabelSelector = labels.Set{
				discoveryv1.LabelServiceName: service,
			}.AsSelector().String()
		}),
	)

	endpointSlices := factory.Discovery().V1().EndpointSlices()
	typedInformer := endpointSlices.TypedInformer()

	monitor := &serviceMonitor{
		factory:     factory,
		informer:    typedInformer,
		lister:      endpointSlices.Lister(),
		namespace:   namespace,
		service:     service,
		backendsmap: make(map[string]bool),
	}

	registration, err := typedInformer.AddTypedEventHandler(
		discoveryinformers.EndpointSliceHandlerFuncs{
			AddFunc: func(*discoveryv1.EndpointSlice) {
				monitor.rebuild()
			},
			UpdateFunc: func(*discoveryv1.EndpointSlice, *discoveryv1.EndpointSlice) {
				monitor.rebuild()
			},
			DeleteFunc: func(discoveryinformers.DeletedEndpointSlice) {
				monitor.rebuild()
			},
		},
	)
	if err != nil {
		return nil, err
	}

	monitor.registration = registration

	return monitor, nil
}

type serviceMonitor struct {
	factory      informers.SharedInformerFactory
	informer     discoveryinformers.EndpointSliceIndexInformer
	lister       discoverylisters.EndpointSliceLister
	registration cache.ResourceEventHandlerRegistration
	namespace    string
	service      string

	lock         sync.RWMutex
	backendsmap  map[string]bool
	backendslist []string
}

// rebuild recomputes the backend snapshot from the informer cache. It is only
// called from the informer's event handler, which invokes handlers sequentially.
func (s *serviceMonitor) rebuild() {
	// The informer is already scoped to the namespace and service, but filter
	// explicitly here as well so that rebuild is correct regardless of how the
	// cache was populated.
	slices, err := s.lister.EndpointSlices(s.namespace).List(labels.Set{
		discoveryv1.LabelServiceName: s.service,
	}.AsSelector())
	if err != nil {
		log.Print(err)

		return
	}

	newmap := make(map[string]bool)
	newlist := make([]string, 0, 8)

	for _, slice := range slices {
		switch slice.AddressType {
		case discoveryv1.AddressTypeIPv4, discoveryv1.AddressTypeIPv6:
		default:
			// FQDN slices cannot be represented by the Endpoints API, and are
			// not usable as backends by Dovecot.
			continue
		}

		for i := range slice.Endpoints {
			endpoint := &slice.Endpoints[i]

			// A nil Ready condition has to be interpreted as ready.
			if endpoint.Conditions.Ready != nil && !*endpoint.Conditions.Ready {
				continue
			}

			for _, address := range endpoint.Addresses {
				if newmap[address] {
					continue
				}

				newmap[address] = true
				newlist = append(newlist, address)
			}
		}
	}

	s.lock.Lock()
	s.backendsmap = newmap
	s.backendslist = newlist
	s.lock.Unlock()
}

func (s *serviceMonitor) Run(ctx context.Context) {
	s.factory.Start(ctx.Done())

	if !cache.WaitForCacheSync(ctx.Done(), s.informer.HasSynced, s.registration.HasSynced) {
		if ctx.Err() == nil {
			log.Print("Failed to sync endpointslices cache")
		}

		return
	}

	<-ctx.Done()
}

// GetBackend returns a backend
func (s *serviceMonitor) GetBackend(ctx context.Context) (string, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	if len(s.backendslist) == 0 {
		return "", errNoAvailableBackends
	}

	return s.backendslist[rand.Intn(len(s.backendslist))], nil
}

// IsBackendAlive returns whether a given backend is available
func (s *serviceMonitor) IsBackendAlive(ctx context.Context, backend string) (bool, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	return s.backendsmap[backend], nil
}
