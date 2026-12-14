> v1.2.1 ~ "Releases publish themselves when a release branch is merged"

## Changes

- Merging a `release/vX.Y.Z` branch into main now tags `vX.Y.Z`, which builds, signs and publishes the engine. Before, a merged release branch did nothing until someone pushed a tag by hand, so v1.2.0 sat unreleased and new servers kept installing v1.0.1.
- The release fails red if the release token isn't available, rather than quietly skipping.
- A release's GitHub notes now come from `RELEASE.md`.

No engine code changes since v1.2.0.
