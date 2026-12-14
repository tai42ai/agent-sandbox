# Release Process

`agent-sandbox` uses repository-level semantic version tags (for example, `v0.1.0`).
Those tags are the source of truth for the controller and runtime daemon images, which the workflow that `v*` tags trigger publishes.

They do not release the Go SDK. See [its versions](clients/go/README.md#versioning-and-releases).

## Repository Release Flow

The project is released on an as-needed basis. The current process is:

1. Push an annotated tag `vX.Y.Z`. Its push triggers the [release workflow](.github/workflows/release-images.yml), which builds and publishes the images.
1. Once the workflow has finished, publish the GitHub Release on the tag. The [Release Guide](docs/release.md#installation-manifests) explains how to generate manifests for it.

See the [Release Guide](docs/release.md) for the details.
