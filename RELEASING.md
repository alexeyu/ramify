# Releasing

[GoReleaser](https://goreleaser.com) cuts releases from a tag:

```console
git tag v0.1.0
git push origin v0.1.0
```

The `Release` workflow then cross-compiles every target, attaches
checksummed archives to the GitHub Release, and updates the Homebrew tap.

The Homebrew cask push needs a `HOMEBREW_TAP_GITHUB_TOKEN` repository secret
with write access to `alexeyu/homebrew-tap`. Without it the release still
succeeds and skips only the cask.

Validate config changes with `goreleaser check`, and dry-run a full build with
`goreleaser release --snapshot --clean`.
