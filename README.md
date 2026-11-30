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
git tag platform-api/vX.Y.Z <commit>
git tag controllers/vX.Y.Z <commit>
git push upstream <tag>
```

Tags resolve through the public Go module proxy within minutes. When the
modules change together, tag each module separately at the same commit.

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
