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

package controllers

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	k8errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

const (
	claimEgressCIDR      = "203.0.113.0/24"
	formerEgressCIDR     = "198.51.100.0/24"
	networkPolicySandbox = "sandbox-a"
)

var (
	networkPolicyResource = schema.GroupResource{Group: networkingv1.GroupName, Resource: "networkpolicies"}
	errInvalidPolicy      = k8errors.NewInvalid(
		schema.GroupKind{Group: networkingv1.GroupName, Kind: "NetworkPolicy"}, networkPolicySandbox,
		field.ErrorList{field.Invalid(field.NewPath("spec", "egress").Index(0), claimEgressCIDR, "not a valid CIDR")})
	errInvalidNoCauses = k8errors.NewInvalid(
		schema.GroupKind{Group: networkingv1.GroupName, Kind: "NetworkPolicy"}, networkPolicySandbox, field.ErrorList{})
	errAdmissionDenied = newAdmissionPolicyDenial("ValidatingAdmissionPolicy 'egress' with binding 'egress' denied request: not allowed")
)

// newAdmissionPolicyDenial builds the error that the API server returns when a ValidatingAdmissionPolicy that names
// no reason denies a write of the policy: a Forbidden error given the reason Invalid, its code and one cause with no field.
func newAdmissionPolicyDenial(message string) *k8errors.StatusError {
	err := k8errors.NewForbidden(networkPolicyResource, networkPolicySandbox, errors.New(message))
	err.ErrStatus.Reason = metav1.StatusReasonInvalid
	err.ErrStatus.Code = http.StatusUnprocessableEntity
	err.ErrStatus.Details.Causes = append(err.ErrStatus.Details.Causes, metav1.StatusCause{Message: message})
	return err
}

func egressTo(cidr string) []networkingv1.NetworkPolicyEgressRule {
	return []networkingv1.NetworkPolicyEgressRule{{
		To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: cidr}}},
	}}
}

func newNetworkPolicyClaim(policy *extensionsv1beta1.SandboxClaimNetworkPolicy) *extensionsv1beta1.SandboxClaim {
	return &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "claim-uid", Generation: 7},
		Spec: extensionsv1beta1.SandboxClaimSpec{
			WarmPoolRef:   extensionsv1beta1.SandboxWarmPoolRef{Name: "pool"},
			NetworkPolicy: policy,
		},
	}
}

// newClaimNetworkPolicy builds the NetworkPolicy that an earlier reconcile of the claim left for the named Sandbox.
func newClaimNetworkPolicy(claim *extensionsv1beta1.SandboxClaim, name, cidr string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: claim.Namespace,
			Labels: map[string]string{extensionsv1beta1.SandboxIDLabel: string(claim.UID)},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(claim, extensionsv1beta1.GroupVersion.WithKind(extensionsv1beta1.SandboxClaimKind)),
			},
			Finalizers: []string{networkPolicyProtectionFinalizer},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{extensionsv1beta1.SandboxIDLabel: string(claim.UID)}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      egressTo(cidr),
		},
	}
}

// newForeignNetworkPolicy builds a NetworkPolicy that another object controls.
func newForeignNetworkPolicy(claim *extensionsv1beta1.SandboxClaim, name string) *networkingv1.NetworkPolicy {
	owner := claim.DeepCopy()
	owner.UID = "another-claim-uid"
	return newClaimNetworkPolicy(owner, name, formerEgressCIDR)
}

func getNetworkPolicy(t *testing.T, c client.Client, name string) *networkingv1.NetworkPolicy {
	t.Helper()
	policy := &networkingv1.NetworkPolicy{}
	err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, policy)
	if k8errors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return policy
}

func TestReconcileNetworkPolicy(t *testing.T) {
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	port := intstr.FromInt32(443)
	claimPolicy := &extensionsv1beta1.SandboxClaimNetworkPolicy{Egress: egressTo(claimEgressCIDR)}
	owner := newNetworkPolicyClaim(nil)

	unlabeled := newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR)
	unlabeled.Labels = nil
	withStoredPorts := newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR)
	withStoredPorts.Spec.Egress[0].Ports = []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}, {Protocol: &udp, Port: &port}}
	denyAll := newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR)
	denyAll.Spec.Egress = nil
	unprotected := newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR)
	unprotected.Finalizers = nil
	deleting := newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR)
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	formerDeleting := newClaimNetworkPolicy(owner, "sandbox-former", formerEgressCIDR)
	formerDeleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}

	testCases := []struct {
		name       string
		policy     *extensionsv1beta1.SandboxClaimNetworkPolicy
		existing   []client.Object
		wantWrites []string
		// want holds the policies after the reconcile, by name.
		want map[string]*networkingv1.NetworkPolicy
		// wantDeleting names the policies that are being deleted after the reconcile.
		wantDeleting []string
		wantErr      string
	}{
		{
			name:       "creates the policy",
			policy:     claimPolicy,
			wantWrites: []string{"create " + networkPolicySandbox},
			want: map[string]*networkingv1.NetworkPolicy{
				networkPolicySandbox: newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR),
			},
		},
		{
			name:       "creates a policy that allows nothing for an empty rule list",
			policy:     &extensionsv1beta1.SandboxClaimNetworkPolicy{},
			wantWrites: []string{"create " + networkPolicySandbox},
			want:       map[string]*networkingv1.NetworkPolicy{networkPolicySandbox: denyAll},
		},
		{
			name:       "updates a policy that differs",
			policy:     claimPolicy,
			existing:   []client.Object{newClaimNetworkPolicy(owner, networkPolicySandbox, formerEgressCIDR)},
			wantWrites: []string{"update " + networkPolicySandbox},
			want: map[string]*networkingv1.NetworkPolicy{
				networkPolicySandbox: newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR),
			},
		},
		{
			name:       "adds the protection finalizer to a policy without it",
			policy:     claimPolicy,
			existing:   []client.Object{unprotected},
			wantWrites: []string{"update " + networkPolicySandbox},
			want: map[string]*networkingv1.NetworkPolicy{
				networkPolicySandbox: newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR),
			},
		},
		{
			name:       "restores a missing label",
			policy:     claimPolicy,
			existing:   []client.Object{unlabeled},
			wantWrites: []string{"update " + networkPolicySandbox},
			want: map[string]*networkingv1.NetworkPolicy{
				networkPolicySandbox: newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR),
			},
		},
		{
			name:     "writes nothing when the policy matches",
			policy:   claimPolicy,
			existing: []client.Object{newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR)},
			want: map[string]*networkingv1.NetworkPolicy{
				networkPolicySandbox: newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR),
			},
		},
		{
			name: "writes nothing when only the defaulted protocol differs",
			policy: &extensionsv1beta1.SandboxClaimNetworkPolicy{Egress: []networkingv1.NetworkPolicyEgressRule{{
				To:    egressTo(claimEgressCIDR)[0].To,
				Ports: []networkingv1.NetworkPolicyPort{{Port: &port}, {Protocol: &udp, Port: &port}},
			}}},
			existing: []client.Object{withStoredPorts},
			want:     map[string]*networkingv1.NetworkPolicy{networkPolicySandbox: withStoredPorts},
		},
		{
			name:       "deletes the policy at once when the field is absent",
			existing:   []client.Object{newClaimNetworkPolicy(owner, networkPolicySandbox, formerEgressCIDR)},
			wantWrites: []string{"update " + networkPolicySandbox, "delete " + networkPolicySandbox},
		},
		{
			name:       "releases a policy being deleted when the field is absent",
			existing:   []client.Object{deleting},
			wantWrites: []string{"update " + networkPolicySandbox},
		},
		{
			name:         "refuses to update a policy being deleted",
			policy:       claimPolicy,
			existing:     []client.Object{deleting},
			wantDeleting: []string{networkPolicySandbox},
			wantErr:      `NetworkPolicy "sandbox-a" is being deleted`,
		},
		{
			name: "does nothing when the field and the policy are absent",
		},
		{
			name:     "refuses a policy that the claim does not control",
			policy:   claimPolicy,
			existing: []client.Object{newForeignNetworkPolicy(owner, networkPolicySandbox)},
			want: map[string]*networkingv1.NetworkPolicy{
				networkPolicySandbox: newForeignNetworkPolicy(owner, networkPolicySandbox),
			},
			wantErr: `NetworkPolicy "sandbox-a" is not controlled by claim "claim". Please use a different claim name or delete the NetworkPolicy manually`,
		},
		{
			name:     "keeps a policy that the claim does not control when the field is absent",
			existing: []client.Object{newForeignNetworkPolicy(owner, networkPolicySandbox)},
			want: map[string]*networkingv1.NetworkPolicy{
				networkPolicySandbox: newForeignNetworkPolicy(owner, networkPolicySandbox),
			},
		},
		{
			name:       "deletes the policy of a former Sandbox",
			policy:     claimPolicy,
			existing:   []client.Object{newClaimNetworkPolicy(owner, "sandbox-former", formerEgressCIDR), newForeignNetworkPolicy(owner, "sandbox-other")},
			wantWrites: []string{"update sandbox-former", "delete sandbox-former", "create " + networkPolicySandbox},
			want: map[string]*networkingv1.NetworkPolicy{
				networkPolicySandbox: newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR),
				"sandbox-other":      newForeignNetworkPolicy(owner, "sandbox-other"),
			},
		},
		{
			name:       "releases the policy of a former Sandbox that is being deleted",
			policy:     claimPolicy,
			existing:   []client.Object{formerDeleting},
			wantWrites: []string{"update sandbox-former", "create " + networkPolicySandbox},
			want: map[string]*networkingv1.NetworkPolicy{
				networkPolicySandbox: newClaimNetworkPolicy(owner, networkPolicySandbox, claimEgressCIDR),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			claim := newNetworkPolicyClaim(tc.policy.DeepCopy())
			scheme := newScheme(t)
			existing := make([]client.Object, 0, len(tc.existing))
			for _, obj := range tc.existing {
				existing = append(existing, obj.DeepCopyObject().(client.Object))
			}
			baseClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing...).Build()
			var writes []string
			reconciler := &SandboxClaimReconciler{Scheme: scheme, Client: recordWrites(baseClient, func(verb string, obj client.Object) {
				writes = append(writes, verb+" "+obj.GetName())
			})}

			err := reconciler.reconcileNetworkPolicy(context.Background(), claim, networkPolicySandbox)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.False(t, shouldSuppressError(err), "the claim must be requeued")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantWrites, writes)
			require.Equal(t, tc.policy, claim.Spec.NetworkPolicy, "the claim's rules must not change")

			policies := &networkingv1.NetworkPolicyList{}
			require.NoError(t, baseClient.List(context.Background(), policies))
			require.Len(t, policies.Items, len(tc.want)+len(tc.wantDeleting))
			for _, got := range policies.Items {
				if got.DeletionTimestamp != nil {
					require.Contains(t, tc.wantDeleting, got.Name)
					continue
				}
				want := tc.want[got.Name]
				require.NotNil(t, want, got.Name)
				require.Equal(t, want.Spec, got.Spec)
				require.Equal(t, want.Labels, got.Labels)
				require.Equal(t, want.OwnerReferences, got.OwnerReferences)
				require.Equal(t, want.Finalizers, got.Finalizers)
			}

			if tc.wantErr == "" {
				writes = nil
				require.NoError(t, reconciler.reconcileNetworkPolicy(context.Background(), claim, networkPolicySandbox))
				require.Empty(t, writes, "a second reconcile must not write")
			}
		})
	}
}

func TestReconcileNetworkPolicyErrors(t *testing.T) {
	claimPolicy := &extensionsv1beta1.SandboxClaimNetworkPolicy{Egress: egressTo(claimEgressCIDR)}
	owner := newNetworkPolicyClaim(nil)
	standing := newClaimNetworkPolicy(owner, networkPolicySandbox, formerEgressCIDR)
	former := newClaimNetworkPolicy(owner, "sandbox-former", formerEgressCIDR)
	errForbidden := k8errors.NewForbidden(networkPolicyResource, networkPolicySandbox, errors.New("denied"))
	errConflict := k8errors.NewConflict(networkPolicyResource, networkPolicySandbox, errors.New("modified"))
	errNotFound := k8errors.NewNotFound(networkPolicyResource, networkPolicySandbox)

	testCases := []struct {
		name     string
		policy   *extensionsv1beta1.SandboxClaimNetworkPolicy
		existing client.Object
		verb     string
		err      error
		// wantErr is nil when the failure counts as success.
		wantErr     error
		wantInvalid bool
	}{
		{name: "list fails", policy: claimPolicy, verb: "list", err: errForbidden, wantErr: errForbidden},
		{name: "get fails", policy: claimPolicy, verb: "get", err: errForbidden, wantErr: errForbidden},
		{name: "get fails with the field absent", verb: "get", err: errForbidden, wantErr: errForbidden},
		{name: "create is invalid", policy: claimPolicy, verb: "create", err: errInvalidPolicy, wantErr: errInvalidPolicy, wantInvalid: true},
		{name: "create is invalid with no causes", policy: claimPolicy, verb: "create", err: errInvalidNoCauses, wantErr: errInvalidNoCauses},
		{name: "create is forbidden", policy: claimPolicy, verb: "create", err: errForbidden, wantErr: errForbidden},
		{name: "create is denied by an admission policy", policy: claimPolicy, verb: "create", err: errAdmissionDenied, wantErr: errAdmissionDenied},
		{name: "create is canceled", policy: claimPolicy, verb: "create", err: context.Canceled, wantErr: context.Canceled},
		{name: "update is invalid", policy: claimPolicy, existing: standing, verb: "update", err: errInvalidPolicy, wantErr: errInvalidPolicy, wantInvalid: true},
		{name: "update conflicts", policy: claimPolicy, existing: standing, verb: "update", err: errConflict, wantErr: errConflict},
		{name: "update is denied by an admission policy", policy: claimPolicy, existing: standing, verb: "update", err: errAdmissionDenied, wantErr: errAdmissionDenied},
		{name: "update is canceled", policy: claimPolicy, existing: standing, verb: "update", err: context.Canceled, wantErr: context.Canceled},
		{name: "delete fails", existing: standing, verb: "delete", err: errForbidden, wantErr: errForbidden},
		{name: "release before the delete fails", existing: standing, verb: "update", err: errForbidden, wantErr: errForbidden},
		{name: "delete is canceled", existing: standing, verb: "delete", err: context.Canceled, wantErr: context.Canceled},
		{name: "delete finds nothing", existing: standing, verb: "delete", err: errNotFound},
		{name: "delete of a former Sandbox's policy fails", policy: claimPolicy, existing: former, verb: "delete", err: errForbidden, wantErr: errForbidden},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newScheme(t)
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tc.existing != nil {
				builder.WithObjects(tc.existing.DeepCopyObject().(client.Object))
			}
			baseClient := builder.Build()
			reconciler := &SandboxClaimReconciler{Scheme: scheme, Client: failNetworkPolicyCall(baseClient, tc.verb, tc.err)}

			err := reconciler.reconcileNetworkPolicy(context.Background(), newNetworkPolicyClaim(tc.policy), networkPolicySandbox)
			if tc.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.wantInvalid, errors.Is(err, ErrNetworkPolicyInvalid))
			require.Equal(t, tc.wantInvalid, shouldSuppressError(err))

			if tc.existing != nil {
				remaining := getNetworkPolicy(t, baseClient, tc.existing.GetName())
				require.NotNil(t, remaining)
				require.Equal(t, egressTo(formerEgressCIDR), remaining.Spec.Egress, "a failed write must leave the policy unchanged")
			}
			if tc.existing != client.Object(standing) {
				require.Nil(t, getNetworkPolicy(t, baseClient, networkPolicySandbox))
			}
		})
	}

	t.Run("the owner's type is unknown", func(t *testing.T) {
		reconciler := &SandboxClaimReconciler{
			Scheme: runtime.NewScheme(),
			Client: fake.NewClientBuilder().WithScheme(newScheme(t)).Build(),
		}
		err := reconciler.reconcileNetworkPolicy(context.Background(), newNetworkPolicyClaim(claimPolicy), networkPolicySandbox)
		require.ErrorContains(t, err, `failed to set controller reference for NetworkPolicy "sandbox-a"`)
		require.Nil(t, getNetworkPolicy(t, reconciler.Client, networkPolicySandbox))
	})
}

// recordWrites calls record before each write to an object.
func recordWrites(base client.WithWatch, record func(verb string, obj client.Object)) client.WithWatch {
	return interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			record("create", obj)
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			record("update", obj)
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			record("patch", obj)
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			record("delete", obj)
			return c.Delete(ctx, obj, opts...)
		},
	})
}

// failNetworkPolicyCall makes every NetworkPolicy call with the given verb return err.
func failNetworkPolicyCall(base client.WithWatch, verb string, err error) client.WithWatch {
	fails := func(obj any, call string) bool {
		_, isPolicy := obj.(*networkingv1.NetworkPolicy)
		_, isPolicyList := obj.(*networkingv1.NetworkPolicyList)
		return call == verb && (isPolicy || isPolicyList)
	}
	return interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if fails(obj, "get") {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if fails(list, "list") {
				return err
			}
			return c.List(ctx, list, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if fails(obj, "create") {
				return err
			}
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if fails(obj, "update") {
				return err
			}
			return c.Update(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if fails(obj, "delete") {
				return err
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
}

// newClaimPod builds a running Pod that carries the claim's label.
func newClaimPod(claim *extensionsv1beta1.SandboxClaim) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: networkPolicySandbox, Namespace: claim.Namespace,
		Labels: map[string]string{extensionsv1beta1.SandboxIDLabel: string(claim.UID)},
	}}
}

// releaseTestNetworkPolicy runs one reconcile of the release controller on the claim's policy.
func releaseTestNetworkPolicy(t *testing.T, c client.Client) ctrl.Result {
	t.Helper()
	reconciler := &SandboxClaimNetworkPolicyReleaseReconciler{Client: c, APIReader: c}
	result, err := reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim"}})
	require.NoError(t, err)
	return result
}

func TestClaimNetworkPolicyStandsUntilClaimPodIsGone(t *testing.T) {
	for _, propagation := range []metav1.DeletionPropagation{metav1.DeletePropagationBackground, metav1.DeletePropagationForeground} {
		t.Run(string(propagation), func(t *testing.T) {
			ctx := context.Background()
			fixture := newOperatingModeFixture(sandboxv1beta1.SandboxOperatingModeRunning, "", &extensionsv1beta1.SandboxClaimNetworkPolicy{})
			c := fixture.build(t)
			require.NoError(t, reconcileTestClaim(ctx, t, c))
			pod := newClaimPod(fixture.claim)
			pod.Finalizers = []string{"example.com/hold"}
			require.NoError(t, c.Create(ctx, pod))

			// The claim's deletion: the garbage collector then deletes the claim's dependents.
			claim := fixture.claim.DeepCopy()
			if propagation == metav1.DeletePropagationForeground {
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(claim), claim))
				claim.Finalizers = []string{metav1.FinalizerDeleteDependents}
				require.NoError(t, c.Update(ctx, claim))
			}
			require.NoError(t, c.Delete(ctx, claim, client.PropagationPolicy(propagation)))
			policy := getNetworkPolicy(t, c, "claim")
			require.NotNil(t, policy)
			require.NoError(t, c.Delete(ctx, policy, client.PropagationPolicy(metav1.DeletePropagationBackground)))

			require.Equal(t, ctrl.Result{RequeueAfter: networkPolicyReleaseRecheckInterval}, releaseTestNetworkPolicy(t, c))
			require.NotNil(t, getNetworkPolicy(t, c, "claim"), "the policy must stand while a pod of the claim runs")

			require.NoError(t, c.Delete(ctx, pod))
			require.Equal(t, ctrl.Result{RequeueAfter: networkPolicyReleaseRecheckInterval}, releaseTestNetworkPolicy(t, c))
			require.NotNil(t, getNetworkPolicy(t, c, "claim"), "the policy must stand while a pod of the claim terminates")

			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			pod.Finalizers = nil
			require.NoError(t, c.Update(ctx, pod))
			require.Equal(t, ctrl.Result{}, releaseTestNetworkPolicy(t, c))
			require.Nil(t, getNetworkPolicy(t, c, "claim"), "the policy must go once the claim's pod is gone")
		})
	}
}

func TestReleaseClaimNetworkPolicy(t *testing.T) {
	claimPolicy := &extensionsv1beta1.SandboxClaimNetworkPolicy{Egress: egressTo(claimEgressCIDR)}
	owner := newNetworkPolicyClaim(claimPolicy)
	recreated := owner.DeepCopy()
	recreated.UID = "another-claim-uid"
	policyNamed := func(mutate func(*networkingv1.NetworkPolicy)) *networkingv1.NetworkPolicy {
		policy := newClaimNetworkPolicy(owner, "claim", claimEgressCIDR)
		mutate(policy)
		return policy
	}
	deleting := func(policy *networkingv1.NetworkPolicy) { policy.DeletionTimestamp = &metav1.Time{Time: time.Now()} }

	testCases := []struct {
		name    string
		objects []client.Object
		// wantStands is whether the policy is still there after the reconcile.
		wantStands  bool
		wantRequeue bool
	}{
		{
			name:       "keeps a policy that is not being deleted",
			objects:    []client.Object{policyNamed(func(*networkingv1.NetworkPolicy) {}), newClaimPod(owner)},
			wantStands: true,
		},
		{
			name:    "releases a policy of a live claim at once",
			objects: []client.Object{owner, policyNamed(deleting), newClaimPod(owner)},
		},
		{
			name:        "keeps a policy whose claim was recreated while a pod of the former claim runs",
			objects:     []client.Object{recreated, policyNamed(deleting), newClaimPod(owner)},
			wantStands:  true,
			wantRequeue: true,
		},
		{
			name:        "keeps a policy that no claim controls while a pod it selects runs",
			objects:     []client.Object{policyNamed(func(p *networkingv1.NetworkPolicy) { deleting(p); p.OwnerReferences = nil }), newClaimPod(owner)},
			wantStands:  true,
			wantRequeue: true,
		},
		{
			name:    "releases a policy of a deleted claim that selects no pod",
			objects: []client.Object{policyNamed(deleting)},
		},
		{
			name: "leaves a policy without the protection finalizer to its other finalizers",
			objects: []client.Object{policyNamed(func(p *networkingv1.NetworkPolicy) {
				deleting(p)
				p.Finalizers = []string{"example.com/hold"}
			})},
			wantStands: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(tc.objects...).Build()
			result := releaseTestNetworkPolicy(t, c)
			require.Equal(t, tc.wantRequeue, result.RequeueAfter > 0)
			require.Equal(t, tc.wantStands, getNetworkPolicy(t, c, "claim") != nil)
		})
	}

	t.Run("a failed release is returned", func(t *testing.T) {
		errUpdate := errors.New("update failed")
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(policyNamed(deleting)).Build()
		reconciler := &SandboxClaimNetworkPolicyReleaseReconciler{Client: failNetworkPolicyCall(c, "update", errUpdate), APIReader: c}
		_, err := reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim"}})
		require.ErrorIs(t, err, errUpdate)
		require.NotNil(t, getNetworkPolicy(t, c, "claim"))
	})

	t.Run("a failed read is returned", func(t *testing.T) {
		errRead := errors.New("read failed")
		for _, kind := range []string{"claim", "pods"} {
			c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(owner, policyNamed(deleting)).Build()
			failing := interceptor.NewClient(c, interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && kind == "claim" {
						return errRead
					}
					return cl.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1.PodList); ok && kind == "pods" {
						return errRead
					}
					return cl.List(ctx, list, opts...)
				},
			})
			if kind == "pods" {
				require.NoError(t, c.Delete(context.Background(), owner.DeepCopy()))
			}
			reconciler := &SandboxClaimNetworkPolicyReleaseReconciler{Client: c, APIReader: failing}
			_, err := reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim"}})
			require.ErrorIs(t, err, errRead, kind)
			require.NotNil(t, getNetworkPolicy(t, c, "claim"), kind)
		}
	})
}
