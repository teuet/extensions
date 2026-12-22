# teuet extensions

This is a public index of recipes for [teuet](https://github.com/teuet/teuet),
an open source supervisor for coding agents. The recipes use teuet's extension
contracts to connect a private push service, answer an Ask from a phone,
relay a chat message, or write a scheduled brief. Two publishers in this
repository hand finished work to GitHub: commits as a
[pull request](recipes/github-pull-request.md), and files as a
[draft release](recipes/github-release.md).

Nothing is installed automatically. Review each recipe and its declared
permissions before enabling it. Keep credentials, destinations, and state
in the host's private configuration.

## Add a recipe

Add a short Markdown file under [recipes](recipes/) and one entry in
[index.json](index.json). Name the upstream repository, pin a full 40-character
commit SHA, and list the maintainer, upstream license, contracts, required
permissions, and recipe path. Start with `experimental` and an empty
`tested_releases` list. Run `go test ./...` to check the index and links.

- **tested** means the recipe passed contract checks against the teuet releases
  listed in its entry.
- **experimental** means release verification is pending.
- **stale** means the recipe failed conformance on the current teuet release.

The index and recipes are available under the [Apache 2.0 license](LICENSE).
