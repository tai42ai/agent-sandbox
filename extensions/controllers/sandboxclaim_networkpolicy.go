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
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

// networkPolicyProtectionFinalizer keeps a claim's NetworkPolicy while it still has to confine a Pod of the claim.
const networkPolicyProtectionFinalizer = "agents.x-k8s.io/network-policy-protection"

// ErrNetworkPolicyInvalid is a sentinel error indicating that the API server rejected the content of the claim's NetworkPolicy.
var ErrNetworkPolicyInvalid = errors.New("invalid network policy")

// reconcileNetworkPolicy makes the claim's NetworkPolicy match spec.networkPolicy.
// The NetworkPolicy has the same name as the claim's Sandbox.
func (r *SandboxClaimReconciler) reconcileNetworkPolicy(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, sandboxName string) error {
	if err := r.deleteNetworkPoliciesOfFormerSandboxes(ctx, claim, sandboxName); err != nil {
		return err
	}

	existing := &networkingv1.NetworkPolicy{}
	err := r.Get(ctx, types.NamespacedName{Name: sandboxName, Namespace: claim.Namespace}, existing)
	if err != nil && !k8errors.IsNotFound(err) {
		return fmt.Errorf("failed to get NetworkPolicy %q: %w", sandboxName, err)
	}
	found := err == nil

	if claim.Spec.NetworkPolicy == nil {
		if !found {
			return nil
		}
		if !metav1.IsControlledBy(existing, claim) {
			log.FromContext(ctx).V(1).Info("Skipping deletion of NetworkPolicy not controlled by claim", "networkPolicy", sandboxName, "claim", claim.Name)
			return nil
		}
		return r.deleteNetworkPolicy(ctx, claim, existing)
	}

	desiredSpec := buildClaimNetworkPolicySpec(claim)
	if !found {
		return r.createNetworkPolicy(ctx, claim, sandboxName, desiredSpec)
	}
	if !metav1.IsControlledBy(existing, claim) {
		return fmt.Errorf("NetworkPolicy %q is not controlled by claim %q. Please use a different claim name or delete the NetworkPolicy manually", sandboxName, claim.Name)
	}
	if !existing.DeletionTimestamp.IsZero() {
		return fmt.Errorf("NetworkPolicy %q is being deleted", sandboxName)
	}
	return r.updateNetworkPolicy(ctx, claim, existing, desiredSpec)
}

// deleteNetworkPoliciesOfFormerSandboxes deletes the claim's NetworkPolicies that are not named after its current Sandbox.
// All of them select the claim's Pod, so a leftover one would keep allowing traffic that the claim no longer allows.
// A claim's Sandbox changes when the previous one is deleted, or when the claim adopts a warm Sandbox after a failed cold create.
func (r *SandboxClaimReconciler) deleteNetworkPoliciesOfFormerSandboxes(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, sandboxName string) error {
	policies := &networkingv1.NetworkPolicyList{}
	if err := r.List(ctx, policies, client.InNamespace(claim.Namespace), client.MatchingLabels(networkPolicyLabels(claim))); err != nil {
		return fmt.Errorf("failed to list NetworkPolicies of claim %q: %w", claim.Name, err)
	}
	for i := range policies.Items {
		policy := &policies.Items[i]
		if policy.Name == sandboxName || !metav1.IsControlledBy(policy, claim) {
			continue
		}
		if err := r.deleteNetworkPolicy(ctx, claim, policy); err != nil {
			return err
		}
	}
	return nil
}

func (r *SandboxClaimReconciler) createNetworkPolicy(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, name string, spec networkingv1.NetworkPolicySpec) error {
	policy := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: claim.Namespace, Labels: networkPolicyLabels(claim),
			Finalizers: []string{networkPolicyProtectionFinalizer},
		},
		Spec: spec,
	}
	if err := controllerutil.SetControllerReference(claim, policy, r.Scheme); err != nil {
		return fmt.Errorf("failed to set controller reference for NetworkPolicy %q: %w", name, err)
	}
	if err := r.Create(ctx, policy); err != nil {
		return networkPolicyWriteError("create", name, err)
	}
	log.FromContext(ctx).Info("Created NetworkPolicy for claim", "networkPolicy", name, "claim", claim.Name)
	return nil
}

func (r *SandboxClaimReconciler) updateNetworkPolicy(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, existing *networkingv1.NetworkPolicy, spec networkingv1.NetworkPolicySpec) error {
	claimUID := string(claim.UID)
	if existing.Labels[extensionsv1beta1.SandboxIDLabel] == claimUID && equality.Semantic.DeepEqual(existing.Spec, spec) &&
		controllerutil.ContainsFinalizer(existing, networkPolicyProtectionFinalizer) {
		return nil
	}
	controllerutil.AddFinalizer(existing, networkPolicyProtectionFinalizer)
	if existing.Labels == nil {
		existing.Labels = make(map[string]string)
	}
	existing.Labels[extensionsv1beta1.SandboxIDLabel] = claimUID
	existing.Spec = spec
	if err := r.Update(ctx, existing); err != nil {
		return networkPolicyWriteError("update", existing.Name, err)
	}
	log.FromContext(ctx).Info("Updated NetworkPolicy for claim", "networkPolicy", existing.Name, "claim", claim.Name)
	return nil
}

// deleteNetworkPolicy removes the policy at once. The claim no longer allows what the policy allows, so the protection
// finalizer must not keep the policy beside the claim's Pod.
func (r *SandboxClaimReconciler) deleteNetworkPolicy(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, policy *networkingv1.NetworkPolicy) error {
	if controllerutil.RemoveFinalizer(policy, networkPolicyProtectionFinalizer) {
		if err := r.Update(ctx, policy); err != nil {
			if k8errors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("failed to release NetworkPolicy %q: %w", policy.Name, err)
		}
	}
	if policy.DeletionTimestamp.IsZero() {
		if err := r.Delete(ctx, policy); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to delete NetworkPolicy %q: %w", policy.Name, err)
		}
	}
	log.FromContext(ctx).Info("Deleted NetworkPolicy of claim", "networkPolicy", policy.Name, "claim", claim.Name)
	return nil
}

// networkPolicyWriteError separates a policy whose content is invalid, which only a change to the claim fixes, from
// every failure that a retry can clear.
func networkPolicyWriteError(verb, name string, err error) error {
	if isInvalidContent(err) {
		return fmt.Errorf("%w: %w", ErrNetworkPolicyInvalid, err)
	}
	return fmt.Errorf("failed to %s NetworkPolicy %q: %w", verb, name, err)
}

// isInvalidContent reports whether err is an Invalid answer whose causes all name a field of the object. An admission
// policy that names no reason also denies with Invalid, its causes naming no field, and is retried like any denial.
func isInvalidContent(err error) bool {
	var status k8errors.APIStatus
	if !k8errors.IsInvalid(err) || !errors.As(err, &status) {
		return false
	}
	details := status.Status().Details
	if details == nil || len(details.Causes) == 0 {
		return false
	}
	for _, cause := range details.Causes {
		if cause.Field == "" {
			return false
		}
	}
	return true
}

func networkPolicyLabels(claim *extensionsv1beta1.SandboxClaim) map[string]string {
	return map[string]string{extensionsv1beta1.SandboxIDLabel: string(claim.UID)}
}

func buildClaimNetworkPolicySpec(claim *extensionsv1beta1.SandboxClaim) networkingv1.NetworkPolicySpec {
	egress := claim.Spec.NetworkPolicy.DeepCopy().Egress
	// The API server stores an omitted protocol as TCP. Without the same default here, the stored
	// rules would always differ from the claim's, and every reconcile would update the policy.
	for i := range egress {
		for j := range egress[i].Ports {
			if egress[i].Ports[j].Protocol == nil {
				egress[i].Ports[j].Protocol = new(corev1.ProtocolTCP)
			}
		}
	}
	return networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{
			MatchLabels: map[string]string{extensionsv1beta1.SandboxIDLabel: string(claim.UID)},
		},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
		Egress:      egress,
	}
}
