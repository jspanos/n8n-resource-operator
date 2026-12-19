//go:build integration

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

package n8n

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestIntegrationWorkflowLifecycle runs the calls the controller makes, in its
// order, against a real n8n (see scripts/n8n-local-apikey.sh):
// create, activate, update while active, deactivate, update while inactive, delete.
func TestIntegrationWorkflowLifecycle(t *testing.T) {
	url, key := os.Getenv("N8N_URL"), os.Getenv("N8N_API_KEY")
	if url == "" || key == "" {
		t.Skip("N8N_URL and N8N_API_KEY not set")
	}
	c := NewClient(url, key)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	wf := &Workflow{
		Name: "operator-integration-" + time.Now().Format("150405"),
		Nodes: []map[string]any{{
			"id": "a1", "name": "Every hour", "type": "n8n-nodes-base.scheduleTrigger",
			"typeVersion": 1.2, "position": []int{0, 0},
			"parameters": map[string]any{"rule": map[string]any{"interval": []map[string]any{{"field": "hours"}}}},
		}},
		Connections: map[string]any{},
		Settings:    map[string]any{"executionOrder": "v1"},
	}

	created, err := c.CreateWorkflow(ctx, wf)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = c.DeleteWorkflow(context.Background(), created.ID) })
	if created.ID == "" || created.Active {
		t.Fatalf("create: want new inactive workflow, got id=%q active=%v", created.ID, created.Active)
	}

	if _, err := c.ActivateWorkflow(ctx, created.ID); err != nil {
		t.Fatalf("activate: %v", err)
	}
	expectActive(ctx, t, c, created.ID, true, "after activate")

	wf.Settings = map[string]any{"executionOrder": "v1", "saveDataSuccessExecution": "all"}
	if _, err := c.UpdateWorkflow(ctx, created.ID, wf); err != nil {
		t.Fatalf("update while active: %v", err)
	}
	expectActive(ctx, t, c, created.ID, true, "after update while active")

	if _, err := c.DeactivateWorkflow(ctx, created.ID); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	expectActive(ctx, t, c, created.ID, false, "after deactivate")

	if _, err := c.UpdateWorkflow(ctx, created.ID, wf); err != nil {
		t.Fatalf("update while inactive: %v", err)
	}
	expectActive(ctx, t, c, created.ID, false, "after update while inactive")

	found, err := c.GetWorkflowByName(ctx, wf.Name)
	if err != nil || found == nil || found.ID != created.ID {
		t.Fatalf("get by name: found=%v err=%v", found, err)
	}

	if err := c.DeleteWorkflow(ctx, created.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
}

func expectActive(ctx context.Context, t *testing.T, c *Client, id string, want bool, when string) {
	t.Helper()
	got, err := c.GetWorkflow(ctx, id)
	if err != nil {
		t.Fatalf("get %s: %v", when, err)
	}
	if got.Active != want {
		t.Fatalf("%s: active=%v, want %v", when, got.Active, want)
	}
}
