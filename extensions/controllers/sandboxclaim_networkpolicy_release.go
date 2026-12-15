// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controllers

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	k8errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/internal/utils"
)

// networkPolicyReleaseRecheckInterval is how often a NetworkPolicy that still confines a Pod of a deleted claim is
// checked again.
const networkPolicyReleaseRecheckInterval = 5 * time.Second

// SandboxClaimNetworkPolicyReleaseReconciler lets a claim's NetworkPolicy that is being deleted go once it no longer
// confines a Pod. While the claim is live, the claim controller decides the policy's deletion and the policy goes at
// once. Once the claim is deleted, the policy stands as long as a Pod that it selects exists, terminating or not.
type SandboxClaimNetworkPolicyReleaseReconciler struct {
	client.Client
	// APIReader reads the claim and the Pods from the API server, so that a lagging cache cannot release a policy early.
	APIReader client.Reader
}

//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;update
//+kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch
//+kubebuilder:rbac:groups=extensions.agents.x-k8s.io,resources=sandboxclaims,verbs=get;list;watch

// Reconcile removes the protection finalizer from a NetworkPolicy being deleted once nothing needs it to stand.
func (r *SandboxClaimNetworkPolicyReleaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	policy := &networkingv1.NetworkPolicy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if policy.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(policy, networkPolicyProtectionFinalizer) {
		return ctrl.Result{}, nil
	}

	mustStand, err := r.confinesPodOfDeletedClaim(ctx, policy)
	if err != nil {
		return ctrl.Result{}, err
	}
	if mustStand {
		return ctrl.Result{RequeueAfter: networkPolicyReleaseRecheckInterval}, nil
	}

	controllerutil.RemoveFinalizer(policy, networkPolicyProtectionFinalizer)
	if err := r.Update(ctx, policy); client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, fmt.Errorf("failed to release NetworkPolicy %q: %w", policy.Name, err)
	}
	log.FromContext(ctx).Info("Released NetworkPolicy being deleted", "networkPolicy", policy.Name)
	return ctrl.Result{}, nil
}

// confinesPodOfDeletedClaim reports whether the policy's claim is gone or being deleted while a Pod that the policy
// selects still exists.
func (r *SandboxClaimNetworkPolicyReleaseReconciler) confinesPodOfDeletedClaim(ctx context.Context, policy *networkingv1.NetworkPolicy) (bool, error) {
	live, err := r.claimIsLive(ctx, policy)
	if err != nil || live {
		return false, err
	}
	selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
	if err != nil {
		return false, fmt.Errorf("failed to read the Pod selector of NetworkPolicy %q: %w", policy.Name, err)
	}
	pods := &corev1.PodList{}
	if err := r.APIReader.List(ctx, pods, client.InNamespace(policy.Namespace), client.MatchingLabelsSelector{Selector: selector}, client.Limit(1)); err != nil {
		return false, fmt.Errorf("failed to list the Pods of NetworkPolicy %q: %w", policy.Name, err)
	}
	return len(pods.Items) > 0, nil
}

// claimIsLive reports whether the claim that controls the policy exists and is not being deleted.
func (r *SandboxClaimNetworkPolicyReleaseReconciler) claimIsLive(ctx context.Context, policy *networkingv1.NetworkPolicy) (bool, error) {
	owner := metav1.GetControllerOf(policy)
	if !utils.MatchesGroupKind(owner, extensionsv1beta1.GroupVersion.Group, extensionsv1beta1.SandboxClaimKind) {
		return false, nil
	}
	claim := &extensionsv1beta1.SandboxClaim{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: policy.Namespace, Name: owner.Name}, claim); err != nil {
		if k8errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get claim %q of NetworkPolicy %q: %w", owner.Name, policy.Name, err)
	}
	return claim.UID == owner.UID && claim.DeletionTimestamp.IsZero(), nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *SandboxClaimNetworkPolicyReleaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("sandboxclaim-networkpolicy-release").
		For(&networkingv1.NetworkPolicy{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return controllerutil.ContainsFinalizer(obj, networkPolicyProtectionFinalizer)
		}))).
		Complete(r)
}
