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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	n8nv1alpha1 "github.com/jspanos/n8n-resource-operator/api/v1alpha1"
	"github.com/jspanos/n8n-resource-operator/internal/n8n"
)

const (
	// finalizerName is the finalizer used to clean up workflows in n8n
	finalizerName = "n8n.slys.dev/workflow-cleanup"

	// forceSyncAnnotation triggers a one-time sync even for CreateOnly/Manual policies
	// After sync completes, the annotation is removed
	forceSyncAnnotation = "n8n.slys.dev/force-sync"

	// Default requeue interval for periodic reconciliation
	defaultRequeueInterval = 5 * time.Minute

	// Error requeue interval
	errorRequeueInterval = 30 * time.Second
)

// N8nWorkflowReconciler reconciles a N8nWorkflow object
type N8nWorkflowReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// OperatorNamespace is the namespace where N8nInstance resources live
	OperatorNamespace string
}

// +kubebuilder:rbac:groups=n8n.slys.dev,resources=n8nworkflows,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=n8n.slys.dev,resources=n8nworkflows/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=n8n.slys.dev,resources=n8nworkflows/finalizers,verbs=update
// +kubebuilder:rbac:groups=n8n.slys.dev,resources=n8ninstances,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile is part of the main kubernetes reconciliation loop
func (r *N8nWorkflowReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	log.V(1).Info("Reconciling N8nWorkflow")

	// Fetch the N8nWorkflow instance
	workflow := &n8nv1alpha1.N8nWorkflow{}
	if err := r.Get(ctx, req.NamespacedName, workflow); err != nil {
		if errors.IsNotFound(err) {
			log.Info("N8nWorkflow resource not found, ignoring")
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to get N8nWorkflow")
		return ctrl.Result{}, err
	}

	// Get n8n API client
	n8nClient, err := r.getN8nClient(ctx, workflow)
	if err != nil {
		log.Error(err, "Failed to create n8n client")
		r.setCondition(workflow, n8nv1alpha1.ConditionTypeReady, metav1.ConditionFalse,
			n8nv1alpha1.ReasonAPIError, fmt.Sprintf("Failed to create n8n client: %v", err))
		if statusErr := r.Status().Update(ctx, workflow); statusErr != nil {
			log.Error(statusErr, "Failed to update status")
		}
		return ctrl.Result{RequeueAfter: errorRequeueInterval}, err
	}

	// Handle deletion
	if !workflow.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, workflow, n8nClient)
	}

	// Add finalizer if it doesn't exist
	if !controllerutil.ContainsFinalizer(workflow, finalizerName) {
		controllerutil.AddFinalizer(workflow, finalizerName)
		if err := r.Update(ctx, workflow); err != nil {
			log.Error(err, "Failed to add finalizer")
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	// Reconcile the workflow
	return r.reconcileWorkflow(ctx, workflow, n8nClient)
}

// getN8nClient creates an n8n API client by looking up the referenced N8nInstance
func (r *N8nWorkflowReconciler) getN8nClient(ctx context.Context, workflow *n8nv1alpha1.N8nWorkflow) (*n8n.Client, error) {
	// instanceRef is required
	if workflow.Spec.InstanceRef == "" {
		return nil, fmt.Errorf("instanceRef is required")
	}

	// Look up the N8nInstance in the operator namespace
	instance := &n8nv1alpha1.N8nInstance{}
	instanceKey := types.NamespacedName{
		Name:      workflow.Spec.InstanceRef,
		Namespace: r.OperatorNamespace,
	}
	if err := r.Get(ctx, instanceKey, instance); err != nil {
		if errors.IsNotFound(err) {
			return nil, fmt.Errorf("N8nInstance %q not found in namespace %q", workflow.Spec.InstanceRef, r.OperatorNamespace)
		}
		return nil, fmt.Errorf("failed to get N8nInstance %q: %w", workflow.Spec.InstanceRef, err)
	}

	// Check if instance is ready
	if !instance.Status.Ready {
		return nil, fmt.Errorf("N8nInstance %q is not ready", workflow.Spec.InstanceRef)
	}

	// Get the resolved URL
	baseURL := instance.GetResolvedURL()
	if baseURL == "" {
		return nil, fmt.Errorf("N8nInstance %q has no URL configured", workflow.Spec.InstanceRef)
	}

	// Get API key from secret (secret must be in operator namespace)
	secret := &corev1.Secret{}
	secretKey := types.NamespacedName{
		Name:      instance.Spec.Credentials.SecretName,
		Namespace: r.OperatorNamespace,
	}
	if err := r.Get(ctx, secretKey, secret); err != nil {
		return nil, fmt.Errorf("failed to get API key secret %q: %w", secretKey, err)
	}

	key := instance.GetSecretKey()
	apiKeyBytes, ok := secret.Data[key]
	if !ok {
		return nil, fmt.Errorf("secret %q does not contain key %q", secretKey, key)
	}

	return n8n.NewClient(baseURL, string(apiKeyBytes)), nil
}

// reconcileWorkflow syncs the workflow to n8n
func (r *N8nWorkflowReconciler) reconcileWorkflow(ctx context.Context, workflow *n8nv1alpha1.N8nWorkflow, n8nClient *n8n.Client) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Check for force-sync annotation
	forceSync := false
	if workflow.Annotations != nil {
		if _, exists := workflow.Annotations[forceSyncAnnotation]; exists {
			forceSync = true
			log.Info("Force sync annotation detected, will sync regardless of policy")
		}
	}

	// Get effective sync policy (default to Always)
	syncPolicy := workflow.Spec.SyncPolicy
	if syncPolicy == "" {
		syncPolicy = n8nv1alpha1.SyncPolicyAlways
	}

	// Handle Manual sync policy - skip all sync operations unless force-sync is set
	if syncPolicy == n8nv1alpha1.SyncPolicyManual && !forceSync {
		log.V(1).Info("SyncPolicy is Manual, skipping reconciliation")
		r.setCondition(workflow, n8nv1alpha1.ConditionTypeReady, metav1.ConditionTrue,
			"SyncPaused", "Sync is paused (syncPolicy: Manual)")
		if statusErr := r.Status().Update(ctx, workflow); statusErr != nil {
			log.Error(statusErr, "Failed to update status")
		}
		return ctrl.Result{RequeueAfter: defaultRequeueInterval}, nil
	}

	// Resolve spec.errorWorkflowRef to the referenced workflow's n8n ID
	errorWorkflowID, notReady := r.resolveErrorWorkflowID(ctx, workflow)
	if notReady != "" {
		log.Info("Waiting for error workflow", "errorWorkflowRef", workflow.Spec.ErrorWorkflowRef, "reason", notReady)
		r.setCondition(workflow, n8nv1alpha1.ConditionTypeReady, metav1.ConditionFalse,
			n8nv1alpha1.ReasonErrorWorkflowNotReady, notReady)
		if statusErr := r.Status().Update(ctx, workflow); statusErr != nil {
			log.Error(statusErr, "Failed to update status")
		}
		return ctrl.Result{RequeueAfter: errorRequeueInterval}, nil
	}

	// Calculate spec hash to detect CRD changes. The resolved error workflow ID is
	// part of it, so a recreated error workflow (new ID) updates this one too.
	currentSpecHash := r.calculateSpecHash(workflow, errorWorkflowID)
	specChanged := workflow.Status.SpecHash != currentSpecHash

	// Convert CRD workflow spec to n8n workflow
	n8nWorkflow, err := r.convertToN8nWorkflow(workflow, errorWorkflowID)
	if err != nil {
		log.Error(err, "Failed to convert workflow spec")
		r.setCondition(workflow, n8nv1alpha1.ConditionTypeReady, metav1.ConditionFalse,
			n8nv1alpha1.ReasonSyncFailed, fmt.Sprintf("Failed to convert workflow: %v", err))
		if statusErr := r.Status().Update(ctx, workflow); statusErr != nil {
			log.Error(statusErr, "Failed to update status")
		}
		return ctrl.Result{RequeueAfter: errorRequeueInterval}, err
	}

	var existingWorkflow *n8n.Workflow

	// Check if workflow already exists in n8n
	if workflow.Status.WorkflowID != "" {
		// Try to get by ID first
		existingWorkflow, err = n8nClient.GetWorkflow(ctx, workflow.Status.WorkflowID)
		if err != nil {
			log.V(1).Info("Failed to get workflow by ID, will search by name", "id", workflow.Status.WorkflowID, "error", err)
			existingWorkflow = nil
		}
	}

	// If not found by ID, search by name
	if existingWorkflow == nil {
		existingWorkflow, err = n8nClient.GetWorkflowByName(ctx, workflow.Spec.Workflow.Name)
		if err != nil {
			log.Error(err, "Failed to search workflow by name")
			r.setCondition(workflow, n8nv1alpha1.ConditionTypeReady, metav1.ConditionFalse,
				n8nv1alpha1.ReasonAPIError, fmt.Sprintf("Failed to search workflow: %v", err))
			if statusErr := r.Status().Update(ctx, workflow); statusErr != nil {
				log.Error(statusErr, "Failed to update status")
			}
			return ctrl.Result{RequeueAfter: errorRequeueInterval}, err
		}
	}

	if existingWorkflow == nil {
		// Create new workflow
		log.Info("Creating new workflow in n8n", "name", workflow.Spec.Workflow.Name)
		created, err := n8nClient.CreateWorkflow(ctx, n8nWorkflow)
		if err != nil {
			log.Error(err, "Failed to create workflow")
			r.setCondition(workflow, n8nv1alpha1.ConditionTypeReady, metav1.ConditionFalse,
				n8nv1alpha1.ReasonSyncFailed, fmt.Sprintf("Failed to create workflow: %v", err))
			r.Recorder.Event(workflow, corev1.EventTypeWarning, "CreateFailed", err.Error())
			if statusErr := r.Status().Update(ctx, workflow); statusErr != nil {
				log.Error(statusErr, "Failed to update status")
			}
			return ctrl.Result{RequeueAfter: errorRequeueInterval}, err
		}
		workflow.Status.WorkflowID = created.ID
		workflow.Status.SpecHash = currentSpecHash
		r.Recorder.Event(workflow, corev1.EventTypeNormal, "Created", fmt.Sprintf("Workflow created with ID %s", created.ID))
		existingWorkflow = created
	} else {
		// Workflow exists - check sync policy before updating
		workflow.Status.WorkflowID = existingWorkflow.ID

		if syncPolicy == n8nv1alpha1.SyncPolicyCreateOnly && !forceSync {
			// CreateOnly: Don't update, just track the workflow
			log.V(1).Info("SyncPolicy is CreateOnly, skipping update", "id", existingWorkflow.ID)
			workflow.Status.SpecHash = currentSpecHash
		} else {
			// Always (or force-sync): Update only if spec changed or forceSync is set
			if specChanged || forceSync {
				if forceSync {
					log.Info("Force sync requested, updating workflow in n8n", "id", existingWorkflow.ID, "name", workflow.Spec.Workflow.Name)
				} else {
					log.Info("Spec changed, updating workflow in n8n", "id", existingWorkflow.ID, "name", workflow.Spec.Workflow.Name)
				}
				updated, err := n8nClient.UpdateWorkflow(ctx, existingWorkflow.ID, n8nWorkflow)
				if err != nil {
					log.Error(err, "Failed to update workflow")
					r.setCondition(workflow, n8nv1alpha1.ConditionTypeReady, metav1.ConditionFalse,
						n8nv1alpha1.ReasonSyncFailed, fmt.Sprintf("Failed to update workflow: %v", err))
					r.Recorder.Event(workflow, corev1.EventTypeWarning, "UpdateFailed", err.Error())
					if statusErr := r.Status().Update(ctx, workflow); statusErr != nil {
						log.Error(statusErr, "Failed to update status")
					}
					return ctrl.Result{RequeueAfter: errorRequeueInterval}, err
				}
				if forceSync {
					r.Recorder.Event(workflow, corev1.EventTypeNormal, "ForceSynced", "Workflow force-synced successfully")
				} else {
					r.Recorder.Event(workflow, corev1.EventTypeNormal, "Updated", "Workflow updated successfully")
				}
				workflow.Status.SpecHash = currentSpecHash
				existingWorkflow = updated
			} else {
				log.V(1).Info("No spec changes, skipping update", "id", existingWorkflow.ID)
			}
		}
	}

	// Handle activation/deactivation
	if workflow.Spec.Active && !existingWorkflow.Active {
		log.Info("Activating workflow", "id", workflow.Status.WorkflowID)
		activated, err := n8nClient.ActivateWorkflow(ctx, workflow.Status.WorkflowID)
		if err != nil {
			log.Error(err, "Failed to activate workflow")
			r.setCondition(workflow, n8nv1alpha1.ConditionTypeReady, metav1.ConditionFalse,
				n8nv1alpha1.ReasonActivationError, fmt.Sprintf("Failed to activate workflow: %v", err))
			r.Recorder.Event(workflow, corev1.EventTypeWarning, "ActivationFailed", err.Error())
			if statusErr := r.Status().Update(ctx, workflow); statusErr != nil {
				log.Error(statusErr, "Failed to update status")
			}
			return ctrl.Result{RequeueAfter: errorRequeueInterval}, err
		}
		workflow.Status.Active = true
		r.Recorder.Event(workflow, corev1.EventTypeNormal, "Activated", "Workflow activated successfully")
		existingWorkflow = activated
	} else if !workflow.Spec.Active && existingWorkflow.Active {
		log.Info("Deactivating workflow", "id", workflow.Status.WorkflowID)
		deactivated, err := n8nClient.DeactivateWorkflow(ctx, workflow.Status.WorkflowID)
		if err != nil {
			log.Error(err, "Failed to deactivate workflow")
			r.setCondition(workflow, n8nv1alpha1.ConditionTypeReady, metav1.ConditionFalse,
				n8nv1alpha1.ReasonActivationError, fmt.Sprintf("Failed to deactivate workflow: %v", err))
			r.Recorder.Event(workflow, corev1.EventTypeWarning, "DeactivationFailed", err.Error())
			if statusErr := r.Status().Update(ctx, workflow); statusErr != nil {
				log.Error(statusErr, "Failed to update status")
			}
			return ctrl.Result{RequeueAfter: errorRequeueInterval}, err
		}
		workflow.Status.Active = false
		r.Recorder.Event(workflow, corev1.EventTypeNormal, "Deactivated", "Workflow deactivated successfully")
		existingWorkflow = deactivated
	} else {
		workflow.Status.Active = existingWorkflow.Active
	}

	// Extract webhook URL if present
	workflow.Status.WebhookURL = r.extractWebhookURL(existingWorkflow)

	// Update status
	now := metav1.Now()
	workflow.Status.LastSyncTime = &now
	workflow.Status.ObservedGeneration = workflow.Generation

	r.setCondition(workflow, n8nv1alpha1.ConditionTypeReady, metav1.ConditionTrue,
		n8nv1alpha1.ReasonSyncSucceeded, "Workflow synced successfully")
	r.setCondition(workflow, n8nv1alpha1.ConditionTypeSynced, metav1.ConditionTrue,
		n8nv1alpha1.ReasonSyncSucceeded, "Workflow synced to n8n")

	if err := r.Status().Update(ctx, workflow); err != nil {
		log.Error(err, "Failed to update status")
		return ctrl.Result{}, err
	}

	// Remove force-sync annotation after successful sync
	if forceSync {
		log.Info("Removing force-sync annotation after successful sync")
		// Re-fetch the workflow to get the latest version before patching
		if err := r.Get(ctx, types.NamespacedName{Name: workflow.Name, Namespace: workflow.Namespace}, workflow); err != nil {
			log.Error(err, "Failed to re-fetch workflow for annotation removal")
			return ctrl.Result{Requeue: true}, nil
		}
		if workflow.Annotations != nil {
			delete(workflow.Annotations, forceSyncAnnotation)
			if err := r.Update(ctx, workflow); err != nil {
				log.Error(err, "Failed to remove force-sync annotation")
				// Don't fail reconciliation, annotation will be removed on next cycle
				return ctrl.Result{Requeue: true}, nil
			}
		}
	}

	log.V(1).Info("Reconciliation complete", "workflowId", workflow.Status.WorkflowID, "active", workflow.Status.Active)
	return ctrl.Result{RequeueAfter: defaultRequeueInterval}, nil
}

// handleDeletion handles the deletion of an N8nWorkflow
func (r *N8nWorkflowReconciler) handleDeletion(ctx context.Context, workflow *n8nv1alpha1.N8nWorkflow, n8nClient *n8n.Client) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(workflow, finalizerName) {
		return ctrl.Result{}, nil
	}

	log.Info("Handling deletion of N8nWorkflow")

	// Delete the workflow from n8n if it exists
	if workflow.Status.WorkflowID != "" {
		log.Info("Deleting workflow from n8n", "id", workflow.Status.WorkflowID)
		err := n8nClient.DeleteWorkflow(ctx, workflow.Status.WorkflowID)
		if err != nil {
			// Check if the workflow was already deleted (not found is acceptable)
			if strings.Contains(err.Error(), "Not Found") || strings.Contains(err.Error(), "not found") {
				log.Info("Workflow already deleted from n8n", "id", workflow.Status.WorkflowID)
			} else {
				// Log as warning but continue with finalizer removal
				log.Info("Failed to delete workflow from n8n (continuing with cleanup)", "error", err)
				r.Recorder.Event(workflow, corev1.EventTypeWarning, "DeleteFailed",
					fmt.Sprintf("Failed to delete workflow from n8n: %v", err))
			}
		} else {
			r.Recorder.Event(workflow, corev1.EventTypeNormal, "Deleted", "Workflow deleted from n8n")
		}
	}

	// Remove finalizer
	controllerutil.RemoveFinalizer(workflow, finalizerName)
	if err := r.Update(ctx, workflow); err != nil {
		log.Error(err, "Failed to remove finalizer")
		return ctrl.Result{}, err
	}

	log.Info("Successfully deleted N8nWorkflow")
	return ctrl.Result{}, nil
}

// resolveErrorWorkflowID returns the n8n ID of the workflow named by
// spec.errorWorkflowRef ("" when no ref is set). When the ref is set but cannot be
// used yet, it returns a non-empty reason instead.
func (r *N8nWorkflowReconciler) resolveErrorWorkflowID(ctx context.Context, workflow *n8nv1alpha1.N8nWorkflow) (id string, notReady string) {
	ref := workflow.Spec.ErrorWorkflowRef
	if ref == "" {
		return "", ""
	}
	if ref == workflow.Name {
		return "", "errorWorkflowRef names this workflow itself"
	}
	target := &n8nv1alpha1.N8nWorkflow{}
	if err := r.Get(ctx, types.NamespacedName{Name: ref, Namespace: workflow.Namespace}, target); err != nil {
		return "", fmt.Sprintf("error workflow %q: %v", ref, err)
	}
	if target.Spec.InstanceRef != workflow.Spec.InstanceRef {
		return "", fmt.Sprintf("error workflow %q is on instance %q, not %q",
			ref, target.Spec.InstanceRef, workflow.Spec.InstanceRef)
	}
	if target.Status.WorkflowID == "" {
		return "", fmt.Sprintf("error workflow %q has no n8n ID yet", ref)
	}
	return target.Status.WorkflowID, ""
}

// convertToN8nWorkflow converts the CRD spec to an n8n API workflow. A non-empty
// errorWorkflowID is written to settings.errorWorkflow, replacing any set there.
func (r *N8nWorkflowReconciler) convertToN8nWorkflow(workflow *n8nv1alpha1.N8nWorkflow, errorWorkflowID string) (*n8n.Workflow, error) {
	n8nWorkflow := &n8n.Workflow{
		Name:   workflow.Spec.Workflow.Name,
		Active: workflow.Spec.Active,
	}

	// Convert nodes
	if len(workflow.Spec.Workflow.Nodes) > 0 {
		n8nWorkflow.Nodes = make([]map[string]any, len(workflow.Spec.Workflow.Nodes))
		for i, node := range workflow.Spec.Workflow.Nodes {
			var nodeMap map[string]any
			if err := json.Unmarshal(node.Raw, &nodeMap); err != nil {
				return nil, fmt.Errorf("failed to unmarshal node %d: %w", i, err)
			}
			n8nWorkflow.Nodes[i] = nodeMap
		}
	}

	// Convert connections
	if workflow.Spec.Workflow.Connections != nil && workflow.Spec.Workflow.Connections.Raw != nil {
		var connections map[string]any
		if err := json.Unmarshal(workflow.Spec.Workflow.Connections.Raw, &connections); err != nil {
			return nil, fmt.Errorf("failed to unmarshal connections: %w", err)
		}
		n8nWorkflow.Connections = connections
	}

	// Convert settings
	if workflow.Spec.Workflow.Settings != nil && workflow.Spec.Workflow.Settings.Raw != nil {
		var settings map[string]any
		if err := json.Unmarshal(workflow.Spec.Workflow.Settings.Raw, &settings); err != nil {
			return nil, fmt.Errorf("failed to unmarshal settings: %w", err)
		}
		n8nWorkflow.Settings = settings
	}
	if errorWorkflowID != "" {
		if n8nWorkflow.Settings == nil {
			n8nWorkflow.Settings = map[string]any{}
		}
		n8nWorkflow.Settings["errorWorkflow"] = errorWorkflowID
	}

	// Convert static data
	if workflow.Spec.Workflow.StaticData != nil && workflow.Spec.Workflow.StaticData.Raw != nil {
		var staticData map[string]any
		if err := json.Unmarshal(workflow.Spec.Workflow.StaticData.Raw, &staticData); err != nil {
			return nil, fmt.Errorf("failed to unmarshal staticData: %w", err)
		}
		n8nWorkflow.StaticData = staticData
	}

	// Convert pin data
	if workflow.Spec.Workflow.PinData != nil && workflow.Spec.Workflow.PinData.Raw != nil {
		var pinData map[string]any
		if err := json.Unmarshal(workflow.Spec.Workflow.PinData.Raw, &pinData); err != nil {
			return nil, fmt.Errorf("failed to unmarshal pinData: %w", err)
		}
		n8nWorkflow.PinData = pinData
	}

	return n8nWorkflow, nil
}

// calculateSpecHash calculates a SHA256 hash of the workflow spec
// Used to detect changes in the CRD without comparing to n8n
func (r *N8nWorkflowReconciler) calculateSpecHash(workflow *n8nv1alpha1.N8nWorkflow, errorWorkflowID string) string {
	// Create a struct with just the fields we care about for comparison.
	// errorWorkflow is omitted when empty so hashes of workflows without a ref
	// stay the same as before the field existed (no needless update on upgrade).
	specData := struct {
		Active        bool                     `json:"active"`
		Workflow      n8nv1alpha1.WorkflowSpec `json:"workflow"`
		ErrorWorkflow string                   `json:"errorWorkflow,omitempty"`
	}{
		Active:        workflow.Spec.Active,
		Workflow:      workflow.Spec.Workflow,
		ErrorWorkflow: errorWorkflowID,
	}

	data, err := json.Marshal(specData)
	if err != nil {
		// If marshaling fails, return empty string to force update
		return ""
	}

	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

// extractWebhookURL extracts the webhook URL from a workflow if it has a webhook trigger
func (r *N8nWorkflowReconciler) extractWebhookURL(workflow *n8n.Workflow) string {
	if workflow == nil || len(workflow.Nodes) == 0 {
		return ""
	}

	for _, node := range workflow.Nodes {
		nodeType, ok := node["type"].(string)
		if !ok {
			continue
		}
		if nodeType == "n8n-nodes-base.webhook" {
			params, ok := node["parameters"].(map[string]any)
			if !ok {
				continue
			}
			path, ok := params["path"].(string)
			if ok {
				return "/webhook/" + path
			}
		}
	}

	return ""
}

// setCondition sets a condition on the workflow status
func (r *N8nWorkflowReconciler) setCondition(workflow *n8nv1alpha1.N8nWorkflow, conditionType string, status metav1.ConditionStatus, reason, message string) {
	condition := metav1.Condition{
		Type:               conditionType,
		Status:             status,
		ObservedGeneration: workflow.Generation,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	}
	meta.SetStatusCondition(&workflow.Status.Conditions, condition)
}

// SetupWithManager sets up the controller with the Manager.
func (r *N8nWorkflowReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&n8nv1alpha1.N8nWorkflow{}).
		Named("n8nworkflow").
		Complete(r)
}
