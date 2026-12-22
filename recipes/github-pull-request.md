# Publish deliveries as GitHub pull requests

This experimental recipe uses the publisher 1.0 contract from the pinned
teuet revision in the index. Install the command on every node that serves
the repository. Build from the extensions checkout with Go 1.22 or later.

```sh
go build -o teuet-publisher-github-pull-request ./publishers/github-pull-request
mkdir -p "$HOME/.local/bin"
install -m 0755 teuet-publisher-github-pull-request "$HOME/.local/bin/"
```

Put the install directory, Git, and GitHub CLI (`gh`) on the node service
account's `PATH`. Authenticate `gh` for github.com as that account or supply
`GH_TOKEN` through its private service configuration. Scope a fine-grained
token to the destination repository with **Contents: Read and write** for
fetching and for creating, updating, and deleting head branches, and
**Pull requests: Read and write** for finding, opening, and closing PRs.
Repository rules must allow the account to manage the `teuet/*` branches.
Deliveries that change GitHub Actions workflow files also need
**Workflows: Read and write**.

Use a teuet build that supports publisher bindings. When adding the
repository, include the binding in the usual `teuet repo add` command.

```sh
teuet repo add --publish-to "github-pull-request=<owner>/<repository>:<branch>"
```

For example, use `github-pull-request=alice/project:main` to open PRs into
`main` in `alice/project`. Git and `gh` use that GitHub repository as their
destination. The PR title and description come from the delivery commit.
The title uses the commit ID when the subject is empty. The description ends
with the operation ID so the delivery can be identified.

Before updating an open PR, the publisher checks that the current head is a
commit in the local repository. If the check fails, it returns an `invalid`
error saying somebody else changed the branch.

An open PR stays `submitted` if it is retargeted. A PR merged into a different
base branch is reported as `unknown` with a reason. A PR merged into the
configured branch is reported as `committed` after fetching that branch and
verifying the merge commit locally. If a withdraw races with a merge and
the request omits the local repository path, query with the repository
path to retrieve the merged result.
