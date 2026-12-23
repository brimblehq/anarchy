# Shared protobuf consistency

The Protobuf consistency workflow compares SHA-256 hashes of the checked-out PR
source and a companion repository's protobuf source. Only CRLF is normalized to
LF; comments, field numbers and all other content must match. Missing files,
missing credentials and inaccessible refs fail the check.

Set the repository secret `PROTO_READ_TOKEN` to a fine-grained token with only
Contents: read access to the required companion repositories. The ordinary
GITHUB_TOKEN cannot read another private repository. Fork PRs cannot pass this
check without a trusted maintainer branch; do not use pull_request_target.

The workflow matrix records the companion repository, source path and default
branch. During the current stack, node.proto compares feat/node-token-swap and
cluster.proto compares integration/lb-storage. Repository variables
`PROTO_NODE_PEER_REF` and `PROTO_CLUSTER_PEER_REF` override these defaults for
coordinated changes; set them to the appropriate companion branch or commit.
After the integration and token branches land, change the defaults to main.
No comparison defaults to the PR branch name or silently skips a missing peer.

Update both companion branches together and rerun both PR checks after pushing
the second branch. Cross-repository pushes do not trigger each other's PR jobs.
The check proves equality at the compared commits, not wire compatibility with
older releases or generated-binding freshness. Require the comparison jobs in
branch protection to make them merge gates; no repository settings are changed
by adding this workflow.

Local use (no token or network required):

    python scripts/check-proto-consistency.py path/to/local.proto path/to/peer.proto

`RegisterRequest` field 7 is allocated to `pool_management_supported` on the
node-pools branch; `rotate_token` uses field 8. The generated-binding regression
checks that a field-7 message cannot request rotation and that rotation emits
field 8. Integrate both schemas without renumbering either field. The older
field-7 token-swap implementation is a pre-release branch: update both server
and agent before releasing it; this change does not migrate a deployed wire
protocol.
