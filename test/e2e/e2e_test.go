//go:build e2e

/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package e2e contains end-to-end tests that run against a live Kubernetes cluster.
package e2e

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/cluster-api-ipam-provider-in-cluster/api/v1alpha2"
)

const (
	providerNamespace       = "capi-ipam-in-cluster-system"
	controllerDeployment    = "capi-ipam-in-cluster-controller-manager"
	webhookService          = "capi-ipam-in-cluster-webhook-service"
	mutatingWebhookConfig   = "capi-ipam-in-cluster-mutating-webhook-configuration"
	validatingWebhookConfig = "capi-ipam-in-cluster-validating-webhook-configuration"
	readinessTimeout        = 3 * time.Minute
	readinessPollInterval   = 2 * time.Second
)

func newE2EClient(t *testing.T) client.Client {
	t.Helper()
	g := NewWithT(t)

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(appsv1.AddToScheme(scheme))
	utilruntime.Must(admissionregistrationv1.AddToScheme(scheme))
	utilruntime.Must(discoveryv1.AddToScheme(scheme))
	utilruntime.Must(v1alpha2.AddToScheme(scheme))

	cfg, err := ctrl.GetConfig()
	g.Expect(err).NotTo(HaveOccurred(), "failed to load kubeconfig")

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	g.Expect(err).NotTo(HaveOccurred(), "failed to create Kubernetes client")

	return c
}

func waitForProviderReady(ctx context.Context, t *testing.T, c client.Client) {
	t.Helper()
	g := NewWithT(t)

	g.Eventually(func(g Gomega) {
		var deploy appsv1.Deployment
		err := c.Get(ctx, client.ObjectKey{
			Namespace: providerNamespace,
			Name:      controllerDeployment,
		}, &deploy)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(deploy.Status.AvailableReplicas).To(BeNumerically(">=", 1), "controller deployment not yet available")

		var mwc admissionregistrationv1.MutatingWebhookConfiguration
		err = c.Get(ctx, client.ObjectKey{
			Name: mutatingWebhookConfig,
		}, &mwc)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(mwc.Webhooks).NotTo(BeEmpty())
		for _, wh := range mwc.Webhooks {
			g.Expect(wh.ClientConfig.CABundle).NotTo(BeEmpty(), "mutating webhook %s CA bundle not yet injected", wh.Name)
		}

		var vwc admissionregistrationv1.ValidatingWebhookConfiguration
		err = c.Get(ctx, client.ObjectKey{
			Name: validatingWebhookConfig,
		}, &vwc)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(vwc.Webhooks).NotTo(BeEmpty())
		for _, wh := range vwc.Webhooks {
			g.Expect(wh.ClientConfig.CABundle).NotTo(BeEmpty(), "validating webhook %s CA bundle not yet injected", wh.Name)
		}

		var slices discoveryv1.EndpointSliceList
		err = c.List(ctx, &slices,
			client.InNamespace(providerNamespace),
			client.MatchingLabels{discoveryv1.LabelServiceName: webhookService},
		)
		g.Expect(err).NotTo(HaveOccurred())
		hasReadyEndpoint := false
		for _, slice := range slices.Items {
			for _, ep := range slice.Endpoints {
				if ep.Conditions.Ready != nil && *ep.Conditions.Ready {
					hasReadyEndpoint = true
					break
				}
			}
		}
		g.Expect(hasReadyEndpoint).To(BeTrue(), "webhook service has no ready endpoints")
	}, readinessTimeout, readinessPollInterval).Should(Succeed())
}

func TestInClusterIPPoolWebhook(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	c := newE2EClient(t)

	waitForProviderReady(ctx, t, c)

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "e2e-ippool-",
		},
	}
	g.Expect(c.Create(ctx, ns)).To(Succeed(), "failed to create test namespace")
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := client.IgnoreNotFound(c.Delete(cleanupCtx, ns)); err != nil {
			t.Logf("warning: failed to delete test namespace %s: %v", ns.Name, err)
		}
	})

	t.Run("accepts a valid InClusterIPPool", func(t *testing.T) {
		g := NewWithT(t)
		subCtx := t.Context()
		pool := &v1alpha2.InClusterIPPool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valid-pool",
				Namespace: ns.Name,
			},
			Spec: v1alpha2.InClusterIPPoolSpec{
				Addresses: []string{"10.0.0.10-10.0.0.20"},
				Prefix:    24,
				Gateway:   "10.0.0.1",
			},
		}

		g.Expect(c.Create(subCtx, pool)).To(Succeed(), "expected valid InClusterIPPool to be accepted")
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(subCtx), 30*time.Second)
			defer cancel()
			if err := client.IgnoreNotFound(c.Delete(cleanupCtx, pool)); err != nil {
				t.Logf("warning: failed to delete test pool %s/%s: %v", pool.Namespace, pool.Name, err)
			}
		})

		var fetched v1alpha2.InClusterIPPool
		g.Expect(c.Get(subCtx, client.ObjectKeyFromObject(pool), &fetched)).To(Succeed())
		g.Expect(fetched.Spec.Addresses).To(Equal([]string{"10.0.0.10-10.0.0.20"}))
		g.Expect(fetched.Spec.Prefix).To(Equal(24))
		g.Expect(fetched.Spec.Gateway).To(Equal("10.0.0.1"))
	})

	t.Run("rejects an invalid InClusterIPPool via live admission webhook", func(t *testing.T) {
		g := NewWithT(t)
		subCtx := t.Context()
		// Addresses span two different /24 subnets; passes CRD schema validation
		// and must be rejected by the validating admission webhook.
		pool := &v1alpha2.InClusterIPPool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "invalid-pool",
				Namespace: ns.Name,
			},
			Spec: v1alpha2.InClusterIPPoolSpec{
				Addresses: []string{"10.0.0.10-10.0.0.20", "10.0.1.10-10.0.1.20"},
				Prefix:    24,
				Gateway:   "10.0.0.1",
			},
		}

		err := c.Create(subCtx, pool)
		g.Expect(err).To(HaveOccurred(), "expected invalid InClusterIPPool to be rejected")
		g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid status error from admission webhook, got: %v", err)
		g.Expect(err.Error()).To(ContainSubstring("provided address belongs to a different subnet than others"))
	})
}
