/*
Copyright 2025.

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
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	n8nv1alpha1 "github.com/jspanos/n8n-resource-operator/api/v1alpha1"
)

func errWf(name, instance, id string) *n8nv1alpha1.N8nWorkflow {
	return &n8nv1alpha1.N8nWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "n8n"},
		Spec: n8nv1alpha1.N8nWorkflowSpec{
			InstanceRef: instance,
			Workflow:    n8nv1alpha1.WorkflowSpec{Name: name},
		},
		Status: n8nv1alpha1.N8nWorkflowStatus{WorkflowID: id},
	}
}

func reconcilerWith(t *testing.T, objs ...*n8nv1alpha1.N8nWorkflow) *N8nWorkflowReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := n8nv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	b := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&n8nv1alpha1.N8nWorkflow{})
	for _, o := range objs {
		b = b.WithObjects(o)
	}
	return &N8nWorkflowReconciler{Client: b.Build(), Scheme: scheme}
}

func TestResolveErrorWorkflowID(t *testing.T) {
	ctx := context.Background()
	r := reconcilerWith(t,
		errWf("alerts", "default", "AbC123"),
		errWf("pending", "default", ""),
		errWf("elsewhere", "other", "Zz9"),
	)

	cases := []struct {
		ref, wantID, wantReason string
	}{
		{"", "", ""},
		{"alerts", "AbC123", ""},
		{"pending", "", "has no n8n ID yet"},
		{"missing", "", "not found"},
		{"elsewhere", "", "is on instance"},
		{"self", "", "names this workflow itself"},
	}
	for _, c := range cases {
		w := errWf("self", "default", "")
		w.Spec.ErrorWorkflowRef = c.ref
		id, reason := r.resolveErrorWorkflowID(ctx, w)
		if id != c.wantID {
			t.Errorf("ref %q: id = %q, want %q", c.ref, id, c.wantID)
		}
		if (c.wantReason == "") != (reason == "") || !strings.Contains(reason, c.wantReason) {
			t.Errorf("ref %q: reason = %q, want it to contain %q", c.ref, reason, c.wantReason)
		}
	}
}

func TestConvertSetsErrorWorkflow(t *testing.T) {
	r := &N8nWorkflowReconciler{}
	w := errWf("job", "default", "")
	w.Spec.Workflow.Settings = &runtime.RawExtension{Raw: []byte(`{"executionOrder":"v1","errorWorkflow":"stale"}`)}

	got, err := r.convertToN8nWorkflow(w, "AbC123")
	if err != nil {
		t.Fatal(err)
	}
	if got.Settings["errorWorkflow"] != "AbC123" || got.Settings["executionOrder"] != "v1" {
		t.Errorf("settings = %v, want errorWorkflow AbC123 and executionOrder kept", got.Settings)
	}

	// no settings in the spec at all
	got, err = r.convertToN8nWorkflow(errWf("job", "default", ""), "AbC123")
	if err != nil {
		t.Fatal(err)
	}
	if got.Settings["errorWorkflow"] != "AbC123" {
		t.Errorf("settings = %v, want errorWorkflow AbC123", got.Settings)
	}

	// no ref: settings from the spec pass through untouched
	got, err = r.convertToN8nWorkflow(w, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Settings["errorWorkflow"] != "stale" {
		t.Errorf("settings = %v, want the spec's errorWorkflow kept", got.Settings)
	}
}

func TestSpecHashIncludesErrorWorkflow(t *testing.T) {
	r := &N8nWorkflowReconciler{}
	w := errWf("job", "default", "")
	none, a, b := r.calculateSpecHash(w, ""), r.calculateSpecHash(w, "A"), r.calculateSpecHash(w, "B")
	if none == a || a == b {
		t.Errorf("hash must change with the error workflow ID: none=%s a=%s b=%s", none, a, b)
	}
}
