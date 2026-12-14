# Release Guide

This guide covers the release process for `agent-sandbox`: the release workflow, the images it publishes, the installation manifests and the release notes.

## Release Workflow

Pushing a `v*` tag triggers the GitHub Actions workflow [`.github/workflows/release-images.yml`](../.github/workflows/release-images.yml). It builds two images for `linux/amd64` and `linux/arm64` with [`dev/tools/push-images`](../dev/tools/push-images) and pushes them, at the tag's name, to the GitHub Container Registry under the lowercased name of the repository it runs in:

-   `ghcr.io/<owner>/<repository>/agent-sandbox-controller:<tag>`
-   `ghcr.io/<owner>/<repository>/sandboxd:<tag>`

The workflow logs in with its own `GITHUB_TOKEN`, so there is no registry secret to configure. It runs on `ubuntu-latest` unless the repository variable `CI_RUNNER` names another runner.

**To trigger the workflow:**

```sh
git tag -a vX.Y.Z -m vX.Y.Z
git push origin vX.Y.Z
```

> [!IMPORTANT]
> The tag must be annotated (`git tag -a`): the version compiled into the binaries is read from annotated tags only.

## Installation Manifests

The workflow publishes images only. To generate the installation manifests in `release_assets/`, run:

```sh
make release-manifests TAG=vX.Y.Z
```

The generated manifests use the image `registry.k8s.io/agent-sandbox/agent-sandbox-controller:<tag>`, which this workflow does not publish. Replace it with the `ghcr.io` image above before you install the manifests or attach them to a GitHub Release.

`make release-publish` is not part of this process. It creates a draft release in the `kubernetes-sigs/agent-sandbox` repository, with the generated manifests unchanged.

## Release Notes Generation

The script [`dev/tools/generate-release-notes`](../dev/tools/generate-release-notes) generates release notes using the Gemini API. It gathers information and sends it to Gemini to create a summary. It reads the previous release and the Pull Requests from the `kubernetes-sigs/agent-sandbox` repository.

The Installation section of the notes names the manifests of `kubernetes-sigs/agent-sandbox` and the `k8s-agent-sandbox` package on PyPI at the new tag. The release workflow publishes neither, so replace that section before you publish the notes.

### Information Used by Gemini

Gemini uses the following information to generate release notes:

-   **Commit Titles and Messages**: All commits between the previous release and the current release.
-   **PR Descriptions**: The body/description of all merged Pull Requests associated with those commits (fetched via `gh pr view`).
-   **Breaking Changes**: Specifically, the body of PRs labeled with `release-note-action-required`.

### Guidance for PR Authors

To ensure high-quality automated release notes, PR authors should follow these best practices:

-   **Write Clear PR Titles and Descriptions**: Since Gemini synthesizes PR descriptions, providing a clear and comprehensive summary of the changes in the PR body helps generate accurate highlights.
-   **Document Breaking Changes Clearly**: If a PR introduces breaking changes or requires user action, add the `release-note-action-required` label and clearly describe the impact and necessary actions in the PR body.
