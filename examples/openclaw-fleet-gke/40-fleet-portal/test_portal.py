# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""
Unit tests for how the fleet portal suspends and wakes an employee.

The Kubernetes API and the storage daemon are mocked, so no cluster is
needed. portal.py loads a kubeconfig and reads DAEMON_TOKEN at import, so
each test loads its own copy by file path through the `portal` fixture.
"""

import hashlib
import importlib.util
import os
from types import SimpleNamespace
from unittest import mock

import pytest
from kubernetes.client import ApiException
from kubernetes.config import ConfigException

PORTAL_PATH = os.path.join(os.path.dirname(__file__), "portal.py")
HEADERS = {"Authorization": "Bearer s3cret"}


class _Stop(Exception):
    """Sentinel that ends idle_sweeper()'s `while True` or a request at a chosen call."""


@pytest.fixture
def portal(monkeypatch):
    """A freshly loaded portal module with its Kubernetes clients mocked,
    plus a Flask test client."""
    monkeypatch.setenv("DAEMON_TOKEN", "test-daemon-token")
    monkeypatch.setenv("NAMESPACE", "test-ns")
    crd = mock.MagicMock()
    with mock.patch("kubernetes.config.load_incluster_config",
                    side_effect=ConfigException("not running in a cluster")), \
         mock.patch("kubernetes.config.load_kube_config"), \
         mock.patch("kubernetes.client.CustomObjectsApi", return_value=crd), \
         mock.patch("kubernetes.client.CoreV1Api"):
        spec = importlib.util.spec_from_file_location("fleet_portal", PORTAL_PATH)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
    module.app.testing = True  # propagate unhandled exceptions instead of a bare 500
    return SimpleNamespace(module=module, crd=crd, client=module.app.test_client())


def _serve(portal, claim_mode, sandbox_mode, true_condition, employees=("alice",)):
    """Make the API return each employee's claim and its sandbox in the given
    modes, and 404 for any other name."""
    claims = {f"oc-{employee}": {
        "metadata": {"name": f"oc-{employee}", "annotations": {
            portal.module.TOKEN_ANNOTATION: hashlib.sha256(b"s3cret").hexdigest()}},
        "spec": {"operatingMode": claim_mode},
        "status": {"sandbox": {"name": f"oc-{employee}-sbx"}},
    } for employee in employees}
    sandboxes = {f"oc-{employee}-sbx": {
        "metadata": {"name": f"oc-{employee}-sbx"},
        "spec": {"operatingMode": sandbox_mode},
        "status": {"conditions": [{"type": true_condition, "status": "True"}]},
    } for employee in employees}
    objects = {"sandboxclaims": claims, "sandboxes": sandboxes}

    def get(group, version, namespace, plural, name):
        if name not in objects[plural]:
            raise ApiException(status=404)
        return objects[plural][name]

    portal.crd.get_namespaced_custom_object.side_effect = get
    portal.crd.list_namespaced_custom_object.return_value = {"items": list(claims.values())}


def _pod(name, node="node-1", terminating=False):
    return SimpleNamespace(
        metadata=SimpleNamespace(uid=name, deletion_timestamp="now" if terminating else None),
        spec=SimpleNamespace(node_name=node))


def _serve_pods(portal, monkeypatch, pods, daemon_nodes=("node-1",), daemon_ok=True):
    """Make the API return each employee's pods, and run a storage daemon on
    each of the given nodes. Return the list of (action, pod) that the daemons
    receive."""
    def list_pods(namespace, label_selector, field_selector=None):
        if label_selector != "app=storage-node-daemon":
            return SimpleNamespace(items=pods[label_selector.partition("=")[2]])
        return SimpleNamespace(items=[
            SimpleNamespace(status=SimpleNamespace(pod_ip="192.0.2.1")) for node in daemon_nodes
            if field_selector in (None, f"spec.nodeName={node}")])

    daemon_calls = []

    def post(url, json, headers, timeout):
        daemon_calls.append((json["action"], json["pod_uid"]))
        return SimpleNamespace(ok=daemon_ok, text="umount: target is busy")

    portal.module.core.list_namespaced_pod.side_effect = list_pods
    monkeypatch.setattr(portal.module.requests, "post", post)
    return daemon_calls


def _assert_only_claim_patched(portal, mode, employee="alice"):
    portal.crd.patch_namespaced_custom_object.assert_called_once_with(
        portal.module.GROUP, portal.module.VERSION, "test-ns", "sandboxclaims",
        f"oc-{employee}", {"spec": {"operatingMode": mode}})


def _mock_unbind_before_patch(portal, monkeypatch):
    """Replace unbind_workspace() with a mock that fails if the claim is
    already patched when the portal calls it."""
    def unbind(employee):
        portal.crd.patch_namespaced_custom_object.assert_not_called()

    unbind_workspace = mock.Mock(side_effect=unbind)
    monkeypatch.setattr(portal.module, "unbind_workspace", unbind_workspace)
    return unbind_workspace


def _hold_pod_lock(portal, employee):
    """Make the employee's lock one that a request holds. Waiting for it
    fails the test instead of blocking it."""
    lock = mock.MagicMock()
    lock.acquire.return_value = False
    lock.__enter__.side_effect = AssertionError("the request waits for the lock")
    portal.module.pod_locks[employee] = lock


def _sweep_once(portal):
    sweeps = iter([None])

    def sleep(seconds):
        if seconds == 30 and next(sweeps, _Stop) is _Stop:  # the pause before a sweep
            raise _Stop()

    with mock.patch("time.sleep", sleep):
        with pytest.raises(_Stop):
            portal.module.idle_sweeper()


def test_suspend_unbinds_the_workspace_then_patches_the_claim(portal, monkeypatch):
    _serve(portal, "Running", "Running", "Ready")
    unbind_workspace = _mock_unbind_before_patch(portal, monkeypatch)
    monkeypatch.setattr(portal.module, "wait_pod_gone", lambda employee, timeout: True)

    response = portal.client.post("/employees/alice/suspend", headers=HEADERS)

    assert response.status_code == 200
    unbind_workspace.assert_called_once_with("alice")
    _assert_only_claim_patched(portal, "Suspended")


@pytest.mark.parametrize("daemon", [{"daemon_nodes": ()}, {"daemon_ok": False}],
                         ids=["no daemon on the node", "daemon answers 500"])
@pytest.mark.parametrize("method, path", [
    ("POST", "/employees/alice/suspend"),
    ("POST", "/employees/alice/rebuild"),
    ("DELETE", "/employees/alice"),
    (None, "idle sweeper"),
])
def test_nothing_is_torn_down_while_the_workspace_cannot_be_unbound(
        portal, monkeypatch, method, path, daemon):
    _serve(portal, "Running", "Running", "Ready")
    _serve_pods(portal, monkeypatch, {"alice": [_pod("alice-pod")]}, **daemon)
    portal.module.last_activity["alice"] = 0
    portal.module.app.testing = False  # answer 500, as the server does
    monkeypatch.setattr(portal.module, "WAKE_TIMEOUT", 1)

    if method is None:
        _sweep_once(portal)
    else:
        with mock.patch("time.sleep"):
            response = portal.client.open(path, method=method, headers=HEADERS)
        assert response.status_code == 500

    portal.crd.patch_namespaced_custom_object.assert_not_called()
    portal.crd.delete_namespaced_custom_object.assert_not_called()


def test_the_live_pod_is_unbound_when_a_terminating_pod_is_listed_first(portal, monkeypatch):
    _serve(portal, "Running", "Running", "Ready")
    daemon_calls = _serve_pods(portal, monkeypatch, {
        "alice": [_pod("old-pod", terminating=True), _pod("live-pod")]})
    portal.module.last_activity["alice"] = 0

    _sweep_once(portal)

    assert daemon_calls == [("unbind", "live-pod")]
    _assert_only_claim_patched(portal, "Suspended")


def test_wake_patches_the_claim_after_the_suspended_pod_is_gone(portal, monkeypatch):
    _serve(portal, "Suspended", "Suspended", "Suspended")

    def pod_gone(employee, timeout):
        portal.crd.patch_namespaced_custom_object.assert_not_called()
        return True

    wait_pod_gone = mock.Mock(side_effect=pod_gone)
    monkeypatch.setattr(portal.module, "wait_pod_gone", wait_pod_gone)
    monkeypatch.setattr(portal.module, "pod_of", lambda employee: mock.Mock())
    monkeypatch.setattr(portal.module, "daemon_bind", mock.Mock())
    monkeypatch.setattr(portal.module, "wait_app_ready", lambda name, deadline: True)

    response = portal.client.post("/employees/alice/wake", headers=HEADERS)

    assert response.status_code == 200
    wait_pod_gone.assert_called_once()
    _assert_only_claim_patched(portal, "Running")


def test_wake_of_a_running_employee_binds_the_live_pod(portal, monkeypatch):
    _serve(portal, "Running", "Running", "Ready")
    daemon_calls = _serve_pods(portal, monkeypatch, {"alice": [_pod("alice-pod")]})
    monkeypatch.setattr(portal.module, "WAKE_TIMEOUT", 1)
    monkeypatch.setattr(portal.module, "wait_app_ready", lambda name, deadline: True)

    response = portal.client.post("/employees/alice/wake", headers=HEADERS)

    assert response.status_code == 200
    assert daemon_calls == [("bind", "alice-pod")]


def test_a_second_wake_binds_the_pod_that_the_first_one_started(portal, monkeypatch):
    _serve(portal, "Suspended", "Suspended", "Suspended")
    pods = {"alice": []}
    daemon_calls = _serve_pods(portal, monkeypatch, pods)
    monkeypatch.setattr(portal.module, "WAKE_TIMEOUT", 1)
    monkeypatch.setattr(portal.module, "wait_app_ready", lambda name, deadline: True)

    def start_pod(group, version, namespace, plural, name, body):
        portal.module.get_claim("alice")["spec"].update(body["spec"])
        pods["alice"] = pods["alice"] or [_pod("new-pod")]

    portal.crd.patch_namespaced_custom_object.side_effect = start_pod

    responses = [portal.client.post("/employees/alice/wake", headers=HEADERS) for _ in range(2)]

    assert [response.status_code for response in responses] == [200, 200]
    assert daemon_calls == [("bind", "new-pod"), ("bind", "new-pod")]


def test_wake_fails_while_the_suspended_pod_is_still_there(portal, monkeypatch):
    _serve(portal, "Suspended", "Suspended", "Suspended")
    monkeypatch.setattr(portal.module, "wait_pod_gone", lambda employee, timeout: False)

    response = portal.client.post("/employees/alice/wake", headers=HEADERS)

    assert response.status_code == 504
    portal.crd.patch_namespaced_custom_object.assert_not_called()


def test_idle_sweeper_unbinds_the_workspace_then_patches_the_claim(portal, monkeypatch):
    _serve(portal, "Running", "Running", "Ready")
    portal.module.last_activity["alice"] = 0
    unbind_workspace = _mock_unbind_before_patch(portal, monkeypatch)

    _sweep_once(portal)

    unbind_workspace.assert_called_once_with("alice")
    _assert_only_claim_patched(portal, "Suspended")


def test_idle_sweeper_goes_on_after_an_employee_it_cannot_suspend(portal, monkeypatch):
    _serve(portal, "Running", "Running", "Ready", employees=("alice", "bob"))
    _serve_pods(portal, monkeypatch, {
        "alice": [_pod("alice-pod", node="node-without-daemon")], "bob": [_pod("bob-pod")]})
    portal.module.last_activity.update(alice=0, bob=0)

    _sweep_once(portal)

    _assert_only_claim_patched(portal, "Suspended", employee="bob")


def test_idle_sweeper_skips_an_employee_whose_pod_a_request_is_changing(portal):
    _serve(portal, "Running", "Running", "Ready")
    portal.module.last_activity["alice"] = 0

    with portal.module.pod_lock("alice"):
        _sweep_once(portal)

    portal.crd.patch_namespaced_custom_object.assert_not_called()


@pytest.mark.parametrize("method, path, changes_pod", [
    ("POST", "/employees", "provision"),
    ("POST", "/employees/alice/suspend", "unbind_workspace"),
    ("POST", "/employees/alice/wake", "set_operating_mode"),
    ("POST", "/employees/alice/rebuild", "unbind_workspace"),
    ("DELETE", "/employees/alice", "unbind_workspace"),
])
def test_requests_hold_the_lock_while_they_change_the_pod(
        portal, monkeypatch, method, path, changes_pod):
    _serve(portal, "Running", "Running", "Ready")
    if path == "/employees":
        def no_claim(employee):
            assert portal.module.pod_lock("alice").locked()

        monkeypatch.setattr(portal.module, "get_claim", no_claim)

    def change(*args, **kwargs):
        assert portal.module.pod_lock("alice").locked()
        raise _Stop()

    monkeypatch.setattr(portal.module, changes_pod, change)

    with pytest.raises(_Stop):
        portal.client.open(path, method=method, headers=HEADERS, json={"employee": "alice"})

    assert not portal.module.pod_lock("alice").locked()


def test_signup_during_a_rebuild_is_refused_and_seeds_nothing(portal, monkeypatch):
    _serve(portal, "Running", "Running", "Ready", employees=())  # the rebuild deleted the claim
    daemon_calls = _serve_pods(portal, monkeypatch, {"alice": []})
    _hold_pod_lock(portal, "alice")

    response = portal.client.post("/employees", json={
        "employee": "alice", "config": {"openclaw.overrides.json": "{}"}})

    assert response.status_code == 409
    assert daemon_calls == []


@pytest.mark.parametrize("method, path", [
    ("POST", "/employees/{}/suspend"),
    ("POST", "/employees/{}/wake"),
    ("POST", "/employees/{}/rebuild"),
    ("DELETE", "/employees/{}"),
])
def test_refused_requests_take_no_lock(portal, method, path):
    _serve(portal, "Running", "Running", "Ready")
    _hold_pod_lock(portal, "alice")

    assert portal.client.open(path.format("alice"), method=method).status_code == 401
    assert portal.client.open(path.format("nobody"), method=method).status_code == 404

    assert list(portal.module.pod_locks) == ["alice"]


@pytest.mark.parametrize("claim_mode, sandbox_mode, true_condition, want", [
    ("Running", "Running", "Ready", "Ready"),
    ("Running", "Suspended", "Suspended", "Waking"),
    ("Running", "Suspended", "Ready", "Waking"),
    ("Suspended", "Running", "Ready", "Suspending"),
    ("Suspended", "Suspended", "Suspended", "Suspended"),
])
def test_state_follows_the_claim(portal, claim_mode, sandbox_mode, true_condition, want):
    _serve(portal, claim_mode, sandbox_mode, true_condition)

    response = portal.client.get("/employees/alice", headers=HEADERS)

    assert response.get_json()["state"] == want
