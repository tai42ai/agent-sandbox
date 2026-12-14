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


def _serve(portal, claim_mode, sandbox_mode, true_condition):
    """Make the API return alice's claim and its sandbox in the given modes."""
    claim = {
        "metadata": {"name": "oc-alice", "annotations": {
            portal.module.TOKEN_ANNOTATION: hashlib.sha256(b"s3cret").hexdigest()}},
        "spec": {"operatingMode": claim_mode},
        "status": {"sandbox": {"name": "oc-alice-sbx"}},
    }
    sandbox = {
        "metadata": {"name": "oc-alice-sbx"},
        "spec": {"operatingMode": sandbox_mode},
        "status": {"conditions": [{"type": true_condition, "status": "True"}]},
    }
    objects = {"sandboxclaims": claim, "sandboxes": sandbox}
    portal.crd.get_namespaced_custom_object.side_effect = \
        lambda group, version, namespace, plural, name: objects[plural]
    portal.crd.list_namespaced_custom_object.return_value = {"items": [claim]}


def _assert_only_claim_patched(portal, mode):
    portal.crd.patch_namespaced_custom_object.assert_called_once_with(
        portal.module.GROUP, portal.module.VERSION, "test-ns", "sandboxclaims",
        "oc-alice", {"spec": {"operatingMode": mode}})


def _mock_unbind_before_patch(portal, monkeypatch):
    """Replace unbind_workspace() with a mock that fails if the claim is
    already patched when the portal calls it."""
    def unbind(employee):
        portal.crd.patch_namespaced_custom_object.assert_not_called()

    unbind_workspace = mock.Mock(side_effect=unbind)
    monkeypatch.setattr(portal.module, "unbind_workspace", unbind_workspace)
    return unbind_workspace


def _sweep_once(portal):
    with mock.patch("time.sleep", side_effect=[None, _Stop()]):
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


def test_wake_patches_the_claim_after_the_suspended_pod_is_gone(portal, monkeypatch):
    _serve(portal, "Suspended", "Suspended", "Suspended")

    def pod_gone(employee, timeout):
        portal.crd.patch_namespaced_custom_object.assert_not_called()
        return True

    wait_pod_gone = mock.Mock(side_effect=pod_gone)
    monkeypatch.setattr(portal.module, "wait_pod_gone", wait_pod_gone)
    monkeypatch.setattr(portal.module, "pod_of", lambda employee, not_before: mock.Mock())
    monkeypatch.setattr(portal.module, "daemon_bind", mock.Mock())
    monkeypatch.setattr(portal.module, "wait_app_ready", lambda name, deadline: True)

    response = portal.client.post("/employees/alice/wake", headers=HEADERS)

    assert response.status_code == 200
    wait_pod_gone.assert_called_once()
    _assert_only_claim_patched(portal, "Running")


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
        monkeypatch.setattr(portal.module, "get_claim", lambda employee: None)

    def change(*args, **kwargs):
        assert portal.module.pod_lock("alice").locked()
        raise _Stop()

    monkeypatch.setattr(portal.module, changes_pod, change)

    with pytest.raises(_Stop):
        portal.client.open(path, method=method, headers=HEADERS, json={"employee": "alice"})

    assert not portal.module.pod_lock("alice").locked()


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
