# Development Guide

This guide provides instructions for building, running, and debugging the agent-sandbox controller.

## Prerequisites

Before you begin, ensure you have the following tools installed:

* [Go](https://golang.org/doc/install)
* [Docker](https://docs.docker.com/get-docker/)
  * [Docker buildx plugin](https://github.com/docker/buildx?tab=readme-ov-file#installing) On Debian-based systems, `apt install docker-buildx-plugin`
* [kind](https://kind.sigs.k8s.io/docs/user/quick-start/#installation) (optional, a convenient tool for running local Kubernetes clusters using Docker container)
* [kubectl](https://kubernetes.io/docs/tasks/tools/install-kubectl/)

## Building the Controller

#### Local binary
To build the controller binary, run the following command:

```sh
make build
```

This will compile the controller and create a binary at `bin/manager`.

#### Pushing to a container registry

For working with a remote cluster you can build and push the controller image to a container registry. The cluster must be able to pull from that registry.

```sh
export IMAGE_PREFIX=<registry-url-with-trailing-slash>
export IMAGE_TAG=<tag>
./dev/tools/push-images --controller-only
```

Without `--controller-only`, `push-images` also builds and pushes the images of the examples.

### Regenerate CRD and RBAC

Whenever any changes are made to the `api/` folder or the `controllers/` folder (kubebuilder tags), you may have to regenerate the CRDs and the RBAC manifests.

```sh
make all 
# which runs dev/tools/fix-go-generate
```

### Regenerate API documentation

Whenever any changes are made to the `api/` folder or the `extensions/`, you may need to regenerate API documentation to keep it up-to-date. You will probably need to rebase your branch.

```sh
make generate-api-docs
```

### Regenerate controller metrics documentation

[`docs/metrics.md`](metrics.md) is generated from the Prometheus metric definitions in [`internal/metrics/`](../internal/metrics/). Regenerate it whenever you add, rename, or relabel a controller metric.

```sh
make generate-metrics-docs
```

## Deploying to cluster

The `spec.operatingMode` and `spec.networkPolicy` fields of the `SandboxClaim` need the CRDs and the controller of this repository. The releases of `kubernetes-sigs/agent-sandbox` have neither field in their CRDs, and their controller image ignores both. If you combine that image with the CRDs of this repository, the API server accepts the fields and nothing acts on them.

Run the commands below from the root of the repository.

#### Deploying to local `kind` cluster

To run the controller on a local `kind` cluster, use the following command:

```sh
EXTENSIONS=true make deploy-kind
```

Leave out `EXTENSIONS=true` if you don't need the `SandboxClaim`, `SandboxTemplate` and `SandboxWarmPool` resources.

This command will:

1.  Create a `kind` cluster named `agent-sandbox`. If one exists, the command deletes it first.
2.  Build the controller's container image.
3.  Push the image to the `kind` cluster.
4.  Deploy the controller to the `kind` cluster.

To deploy the latest **published** images from `registry.k8s.io/agent-sandbox/`
instead of building them locally (no container build required, but the two
fields above have no effect):

```sh
make deploy-kind SKIP_BUILD=true
```

The published image tag is resolved automatically from `registry.k8s.io` at
deploy time (the newest stable `vX.Y.Z`, so no per-release bump is needed);
pin a specific release with `IMAGE_TAG`:

```sh
make deploy-kind SKIP_BUILD=true IMAGE_TAG=v0.5.4
```

Note that only `agent-sandbox-controller` is deployed by `deploy-kind` itself;
any runtime images referenced by your Sandbox resources (e.g. `chrome-sandbox`,
`python-runtime-sandbox`) must be pullable from a registry the cluster can
reach.

You can verify that the controller is running by checking the pods in the `agent-sandbox-system` namespace:

```sh
kubectl get pods -n agent-sandbox-system
```

#### Deploying to a remote cluster

Make sure your kubectl context is set to the cluster you want to deploy to.

First [push the controller image](#pushing-to-a-container-registry). Then run these commands in the same shell, because `deploy-to-kube` also reads `IMAGE_PREFIX` and `IMAGE_TAG`:

```sh
./dev/tools/deploy-to-kube --extensions
kubectl -n agent-sandbox-system rollout status deployment --timeout=180s
```

Leave out `--extensions` if you don't need the `SandboxClaim`, `SandboxTemplate` and `SandboxWarmPool` resources.

## Debugging the Controller

There are several ways to debug the controller while it's running in the cluster.

### View Controller Logs

To view the controller's logs, use the `kubectl logs` command. First, find the name of the controller's pod:

```sh
kubectl get pods -n agent-sandbox-system
```

Then, view the logs for that pod:

```sh
kubectl logs -n agent-sandbox-system <pod-name>
```

### Accessing the Controller Pod

The controller image is distroless and does not include a shell. Start an ephemeral debugging container in the controller's pod instead:

```sh
kubectl debug -it -n agent-sandbox-system <pod-name> --image=busybox:1.37 --target=agent-sandbox-controller -- /bin/sh
```

The shell runs in the debugging container. `--target` makes the controller's processes visible when the container runtime supports process namespace targeting.

### Running the Controller on the Host

For a faster feedback loop, you can run the controller directly on your host machine and have it connect to the `kind` cluster.

1.  **Get the `kubeconfig` for the `kind` cluster:**

    ```sh
    kind get kubeconfig --name agent-sandbox > /tmp/kubeconfig
    ```

2.  **Set the `KUBECONFIG` environment variable:**

    ```sh
    export KUBECONFIG=/tmp/kubeconfig
    ```

3.  **Apply the CRD:**

    ```sh
    kubectl apply -f ./k8s/crds/
    ```
4.  **Run the controller:**

    ```sh
    go run ./cmd/agent-sandbox-controller
    ```

The controller will now be running on your host machine and will be connected to the `kind` cluster. You can now use a debugger like Delve to debug the controller.

## AI-Assisted Development

To improve productivity and maintain consistency, this project supports the use of AI coding assistants. We provide a set of instructions and guidelines for AI agents in the [`.agents/skills/`](../.agents/skills/) directory located at the repository root.

These skills cover:
*   **Kubernetes API Conventions**: Guidelines for creating and modifying CRDs.
*   **Development Rules**: Project-specific rules like Go style and CLA considerations.

If you are using an AI assistant to contribute, please reference these skills to ensure your contributions align with project standards.

## CI/CD

GitHub Actions runs the CI of this repository. The [GitHub Workflows](../.github/workflows) are:

*   [`gate.yml`](../.github/workflows/gate.yml) runs `make lint-go`, `make lint-api`, `make test-unit` and `make build` on every pull request and on every push to the `main` branch.
*   [`ci.yml`](../.github/workflows/ci.yml) lints the workflows on every pull request that changes one.
*   [`check.yml`](../.github/workflows/check.yml) checks that the tables of contents are up to date.
*   [`release-images.yml`](../.github/workflows/release-images.yml) publishes the images of a release, see [Release Process](#release-process).

The scripts in the [`dev/ci/`](../dev/ci/) directory are jobs that [Prow](https://prow.k8s.io) runs for the `kubernetes-sigs/agent-sandbox` repository. No workflow of this repository runs them, so run the ones that cover your change yourself. They include the e2e tests and the check that generated files are up to date.

Running `dev/ci/presubmits/test-autogen-up-to-date` locally requires a clean working tree: commit or stash (`git stash -u`) your changes first.

### Pull Requests

A maintainer merges a pull request on GitHub after its review and its workflows pass. No bot merges pull requests, marks inactive ones as stale, closes them, or reacts to commands in comments such as `/label`. No workflow checks the CLA.

### Release Process

For information about the released images and the release workflow, see the [Release Guide](release.md).
