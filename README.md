# GECKO

<p align="center">
	<img src="docs/logos/gecko-logo.png" width=400px>
</p>

---

GCP Engine for Cluster Kubernetes Orchestration. Bringing the HyperShift project to Google Cloud Platform.

---

## Running pull request builds

Konflux publishes the images built for every pull request against `main` to a
development Artifact Registry repository, tagged with the PR's head commit SHA
(full and 7-character short):

```
northamerica-northeast2-docker.pkg.dev/gcp-hcp-commons-dev/gcp-hcp-pr-images/gecko-controllers:<sha>
northamerica-northeast2-docker.pkg.dev/gcp-hcp-commons-dev/gcp-hcp-pr-images/gecko-platform-api-server:<sha>
```

The optional `<component>-publish-pr-images` check on the PR turns green once
the images are pushed. Dev-all-in-one and platform-ci e2e environments can pull
them directly; members of `gcp-hcp-eng@redhat.com` can pull them with their own
gcloud credentials. Images are deleted after 14 days; push to the PR or re-run
the check to publish them again.

## Go modules

This repository contains several Go modules and no root module: `orlop`,
`platform-api`, `controllers`, and `marketplace-signup`. Each is consumable
independently by version.

### Publishing

A module is published by pushing a path-prefixed Git tag at the commit to
publish (the directory prefix is required for modules that do not live at the
repository root):

```
git tag orlop/vX.Y.Z <commit>
git push upstream <tag>
```

Tags resolve through the public Go module proxy within minutes.

Publish dependencies before dependents, and bump requires in between:

1. Tag the dependency first (for example `orlop/vX.Y.Z`) and wait for it to
   resolve. Run the check from a directory outside this repository, with the
   public proxy selected:
   `GONOPROXY=none GOPROXY=https://proxy.golang.org go list -m github.com/openshift-online/gecko/orlop@vX.Y.Z`
   (inside the repository, the directory `replace` directives can make the
   query report a version as resolved when the proxy cannot serve it;
   `GONOPROXY=none` ensures Go queries the public proxy even when `GOPRIVATE`
   or `GONOPROXY` matches this module).
2. Merge a small change updating each dependent module's `go.mod` `require`
   to the published version (`go get github.com/openshift-online/gecko/orlop@vX.Y.Z`
   from inside the dependent module). `go mod tidy` does not track the latest
   tags automatically, and a dependent tagged while still requiring an older
   sibling version resolves that older version for consumers — which fails to
   compile if the dependent uses newer sibling APIs. In-tree builds cannot
   detect the staleness because the directory `replace` directives mask it.
3. Verify the dependent builds against its recorded sibling versions: copy the
   dependent module out of the repository, drop its directory `replace`
   directives (`go mod edit -dropreplace=github.com/openshift-online/gecko/orlop`),
   and run `go mod tidy && go test ./...` on the copy. The copy resolves only
   the versions recorded in its `go.mod` — the consumer's view. Then compare
   the copy's sibling `require` versions before and after `go mod tidy`: if
   tidy upgraded a sibling version, the recorded one is too old to provide an
   imported package (tests passed against tidy's upgrade, not the recorded
   version) — update the original commit's require and redo this step. A
   failure at any point means the recorded sibling version is stale or broken:
   fix step 2 before tagging. (A version can resolve in step 1 and still be
   too old; resolution and correctness are different checks.)
4. Tag the dependent (for example `platform-api/vX.Y.Z`) at the commit merged
   in step 2.

The directory `replace` directives make step 2 look optional — in-tree builds
work either way — but it is required for consumers, who ignore the replaces.

### Consuming

```
go get github.com/openshift-online/gecko/platform-api@vX.Y.Z
```

`platform-api` v0.1.0 carries a placeholder transitive `orlop` require, so
consumers of that version must also require `orlop` explicitly (as gcp-hcp-ctl
does). Newer `platform-api` tags carry a real transitive `orlop` require and a
single require is enough.

### Why the modules keep directory `replace` directives

`platform-api` and `controllers` deliberately keep `replace` directives
pointing at their sibling modules (`../orlop`, `../platform-api`): orlop (the
API framework) and its consumers evolve together — most commits touching
`orlop/` also touch `platform-api/` or `controllers/` — and the replaces let
one PR change several modules atomically. The replaces affect only builds
inside this repository; consumers ignore them and resolve the `require`
versions through the proxy. `go mod tidy` preserves real required versions
alongside a directory replace, so the requires always reflect the last
published tags.
