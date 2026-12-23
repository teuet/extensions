# Publish delivered files as a GitHub release

This experimental recipe uses the publisher 1.0 contract from the pinned
teuet revision in the index. The publisher takes deliveries of files. Its
tests run against a fake server. Two deliveries went through teuet and the real
GitHub with it: one published as delivered, and one whose asset was replaced
before publishing, which teuet noticed and reviewed again.

Build from the extensions checkout with Go 1.22 or later.

```sh
go build -o teuet-publisher-github-release ./publishers/github-release
mkdir -p "$HOME/.local/bin"
install -m 0755 teuet-publisher-github-release "$HOME/.local/bin/"
```

Install it on every node that serves the place. Put the install directory and
GitHub CLI (`gh`) on the node service account's `PATH`. Authenticate `gh` for
github.com as that account or supply `GH_TOKEN` through its private service
configuration. The publisher asks `gh auth token` for the credential. Scope a
fine-grained token to the destination repository with **Contents: Read and
write**. GitHub hides drafts from an account that cannot write, and the
publisher then reports `unknown`.

The destination needs at least one commit, because publishing a release
creates a tag. Register it as a place without a checkout:

```sh
teuet repo add --external site --target "github-release=github.com/alice/site"
```

Add the repository ID with an empty path to `repo_roots` in the node's
`node.json`: `{"<REPO_ID>": ""}`. A running node applies it at its next
heartbeat.

A file with a token, a key or a password-like value refuses the whole
delivery. Email addresses, internal addresses and absolute local paths are
listed for the reviewer, who judges each before the files leave.

## Approve a delivery

Each delivery becomes one draft release. Its name is the first heading of a
Markdown file in the root of the delivery, else the operation ID. Read the
files on GitHub and publish the draft to approve it. You may change the tag
and the name, and add notes.

Wait while the description says that the upload is not finished. A query
answers `unknown` with the reason `upload incomplete, publish again` for such
a draft, and the next publish repairs it. If you publish it anyway, the
missing files show as differences.

- Keep the block at the end of the description. It holds the operation ID,
  which is how the publisher finds the release, and the asset name of each
  delivered file.
- A name like `report.md` stays as it is. A path with a directory or with
  characters GitHub would replace gets a name like
  `sub-data-1a2b3c4d5e6f.txt`.
- A corrected delivery updates the same draft and replaces its assets, name
  and description. While the release is a draft, a publish call also undoes
  changes people made to the assets.
- After you publish, the publisher never changes the release. It hands teuet
  the files the release holds now, so assets that people replaced, added or
  removed show as differences. `result_ref` is `<tag>#<release ID>@<hash>`,
  and the hash changes whenever the assets do.
- A withdrawn delivery deletes the draft. A withdraw of a draft that is
  already gone answers `rejected`, and a query answers `unknown`.

A release takes at most 1000 files. Only regular files are published, and
file modes are not kept. GitHub takes no empty files, so a delivery with one
is refused before anything is created.

GitHub hides drafts from an account that has lost write access. A withdraw
then answers that the draft was already deleted, although it still exists.
