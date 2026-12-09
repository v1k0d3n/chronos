/*
Copyright 2026 Chronos project and its authors.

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

package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	chronosv1alpha1 "github.com/v1k0d3n/chronos/api/v1alpha1"
	"github.com/v1k0d3n/chronos/internal/redact"
	"github.com/v1k0d3n/chronos/internal/watcher"
)

// A credential is never stored — and that has to hold for every record written
// about a change, not only for the snapshots. The ChangeEvent's one-line
// summary is computed from the live objects, so it is the place a withheld
// value could slip back in: "data.password: <old> -> <new>".
//
// These tests run the real watcher against a real API server, change values the
// redactor withholds, and search everything Chronos wrote about the object for
// the values, their base64 encoding, and the first 40 characters of either
// (what a truncated summary would show).
var _ = Describe("A change to a redacted value", Ordered, ContinueOnFailure, func() {
	ctx := context.Background()

	const (
		ns = "redaction-test"
		// Only this installation knows this field is sensitive.
		policyField = "/data/app.properties"
	)

	var (
		// Writes as a person makes them. The test binary's own field manager,
		// "controller.test", reads as a controller, and the watcher would drop
		// its changes as bookkeeping.
		person      client.Client
		stopWatcher context.CancelFunc
	)

	meta := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: ns} }

	// eventFor waits for the record the watcher writes for one object version.
	eventFor := func(kind string, obj client.Object, verb string) *chronosv1alpha1.ChangeEvent {
		ev := &chronosv1alpha1.ChangeEvent{}
		key := types.NamespacedName{Namespace: ns, Name: watcher.EventName(kind, obj.GetName(), verb, obj.GetResourceVersion())}
		Eventually(func() error { return k8sClient.Get(ctx, key, ev) }, 10*time.Second, 100*time.Millisecond).
			Should(Succeed(), "the watcher recorded no %s of %s %s", verb, kind, obj.GetName())
		return ev
	}

	// change creates obj, waits until its creation is recorded, applies mutate
	// as an update, and returns the record of the update.
	change := func(kind string, obj client.Object, mutate func()) *chronosv1alpha1.ChangeEvent {
		Expect(person.Create(ctx, obj)).To(Succeed())
		eventFor(kind, obj, "create")
		mutate()
		Expect(person.Update(ctx, obj)).To(Succeed())
		return eventFor(kind, obj, "update")
	}

	// leakedForms is what would give a value away.
	leakedForms := func(value string) []string {
		encoded := base64.StdEncoding.EncodeToString([]byte(value))
		forms := []string{value, encoded}
		for _, s := range []string{value, encoded} {
			if len(s) > 40 {
				forms = append(forms, s[:40])
			}
		}
		return forms
	}

	// expectWithheld checks every ChangeEvent and ResourceSnapshot recorded
	// about the object: none may contain any form of the values, and the update
	// must still say which field changed.
	expectWithheld := func(update *chronosv1alpha1.ChangeEvent, field string, values ...string) {
		target := update.Spec.Target.Name
		var records []any
		events := &chronosv1alpha1.ChangeEventList{}
		Expect(k8sClient.List(ctx, events, client.InNamespace(ns))).To(Succeed())
		for i := range events.Items {
			if events.Items[i].Spec.Target.Name == target {
				records = append(records, events.Items[i])
			}
		}
		snapshots := &chronosv1alpha1.ResourceSnapshotList{}
		Expect(k8sClient.List(ctx, snapshots, client.InNamespace(ns))).To(Succeed())
		for i := range snapshots.Items {
			if snapshots.Items[i].Spec.Target.Name == target {
				records = append(records, snapshots.Items[i])
			}
		}
		// The create and the update, and a snapshot either side of the update.
		Expect(len(records)).To(BeNumerically(">=", 4))

		for _, rec := range records {
			raw, err := json.Marshal(rec)
			Expect(err).NotTo(HaveOccurred())
			for _, v := range values {
				for _, form := range leakedForms(v) {
					Expect(string(raw)).NotTo(ContainSubstring(form), "a record about %s gives away a redacted value", target)
				}
			}
		}

		Expect(update.Spec.ChangedFields).To(ContainElement(field), "the change itself must stay visible")
		Expect(update.Spec.Summary).To(Equal(field + ": changed (redacted)"))
		Expect(update.Spec.Redacted).To(BeTrue())
	}

	BeforeAll(func() {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: ns},
		}))).To(Succeed())
		person = client.WithFieldOwner(k8sClient, "kubectl-edit")

		Expect(k8sClient.Create(ctx, &chronosv1alpha1.ChronosConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			Spec: chronosv1alpha1.ChronosConfigSpec{NamespaceOverrides: []chronosv1alpha1.NamespacePolicy{{
				Namespace:    ns,
				FilterPolicy: chronosv1alpha1.FilterPolicy{RedactFields: []string{policyField}},
			}}},
		})).To(Succeed())

		w := watcher.New(cfg, k8sClient, testSystemNamespace, []string{ns})
		w.SetRedactionKey(redact.EphemeralKey())
		var watchCtx context.Context
		watchCtx, stopWatcher = context.WithCancel(ctx)
		go func() {
			defer GinkgoRecover()
			Expect(w.Start(watchCtx)).To(Succeed())
		}()

		// Creates are ignored until the watcher's caches have synced (they would
		// otherwise be the initial list). Once it records one, it is live.
		Eventually(func(g Gomega) {
			probe := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{GenerateName: "probe-", Namespace: ns}}
			g.Expect(person.Create(ctx, probe)).To(Succeed())
			key := types.NamespacedName{Namespace: ns, Name: watcher.EventName("ConfigMap", probe.Name, "create", probe.ResourceVersion)}
			g.Eventually(func() error {
				return k8sClient.Get(ctx, key, &chronosv1alpha1.ChangeEvent{})
			}, 2*time.Second, 100*time.Millisecond).Should(Succeed())
		}, 30*time.Second, 100*time.Millisecond).Should(Succeed(), "the watcher never started recording")
	})

	AfterAll(func() {
		stopWatcher()
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &chronosv1alpha1.ChronosConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		}))).To(Succeed())
	})

	It("does not give away a Secret value", func() {
		before, after := "CANARY-secret-before-0001", "CANARY-secret-after-0002"
		s := &corev1.Secret{ObjectMeta: meta("db"), Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{"password": []byte(before)}}
		ev := change("Secret", s, func() { s.Data["password"] = []byte(after) })
		expectWithheld(ev, "data.password", before, after)
	})

	It("does not give away a ConfigMap entry whose key names a credential", func() {
		before, after := "CANARY-cm-before-0001", "CANARY-cm-after-0002"
		cm := &corev1.ConfigMap{ObjectMeta: meta("db-config"), Data: map[string]string{"db_password": before}}
		ev := change("ConfigMap", cm, func() { cm.Data["db_password"] = after })
		expectWithheld(ev, "data.db_password", before, after)
	})

	It("does not give away an environment variable whose name names a credential", func() {
		before, after := "CANARY-env-before-0001", "CANARY-env-after-0002"
		replicas := int32(1)
		dep := &appsv1.Deployment{ObjectMeta: meta("api"), Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "api", Image: "example/api:1",
					Env: []corev1.EnvVar{{Name: "DB_PASSWORD", Value: before}},
				}}},
			},
		}}
		ev := change("Deployment", dep, func() { dep.Spec.Template.Spec.Containers[0].Env[0].Value = after })
		expectWithheld(ev, "spec.template.spec.containers[0].env[0].value", before, after)
	})

	It("does not give away an annotation whose key names a credential", func() {
		before, after := "CANARY-annotation-before-0001", "CANARY-annotation-after-0002"
		cm := &corev1.ConfigMap{ObjectMeta: meta("annotated")}
		cm.Annotations = map[string]string{"example.com/api-token": before}
		ev := change("ConfigMap", cm, func() { cm.Annotations["example.com/api-token"] = after })
		expectWithheld(ev, "metadata.annotations.example.com/api-token", before, after)
	})

	It("does not give away the beginning of a long credential", func() {
		// Longer than the 40 characters a summary shows of a value.
		before := "CANARY-long-before-" + strings.Repeat("a1b2c3d4", 6)
		after := "CANARY-long-after-" + strings.Repeat("e5f6g7h8", 6)
		cm := &corev1.ConfigMap{ObjectMeta: meta("long-key"), Data: map[string]string{"api_key": before}}
		ev := change("ConfigMap", cm, func() { cm.Data["api_key"] = after })
		expectWithheld(ev, "data.api_key", before, after)
	})

	It("does not give away a value that is shaped like a credential", func() {
		before := "postgres://app:CANARY-url-before-0001@db.example.com/app"
		after := "postgres://app:CANARY-url-after-0002@db.example.com/app"
		cm := &corev1.ConfigMap{ObjectMeta: meta("upstream"), Data: map[string]string{"upstream": before}}
		ev := change("ConfigMap", cm, func() { cm.Data["upstream"] = after })
		expectWithheld(ev, "data.upstream", before, after)
	})

	It("does not give away a field the ChronosConfig redacts", func() {
		before, after := "CANARY-properties-before-0001", "CANARY-properties-after-0002"
		cm := &corev1.ConfigMap{ObjectMeta: meta("app"), Data: map[string]string{"app.properties": before}}
		ev := change("ConfigMap", cm, func() { cm.Data["app.properties"] = after })
		expectWithheld(ev, "data.app.properties", before, after)
	})

	It("still shows the values of a field that is not redacted", func() {
		cm := &corev1.ConfigMap{ObjectMeta: meta("plain"), Data: map[string]string{"setting": "blue"}}
		ev := change("ConfigMap", cm, func() { cm.Data["setting"] = "green" })
		Expect(ev.Spec.Summary).To(Equal("data.setting: blue -> green"))
		Expect(ev.Spec.ChangedFields).To(Equal([]string{"data.setting"}))
		Expect(ev.Spec.Redacted).To(BeFalse())
	})
})
