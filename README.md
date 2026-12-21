# Reva, the fork of OpenCloud

![REVA Logo](https://raw.githubusercontent.com/cs3org/logos/efd3d2649478193e74f3de5a41247445941026b6/reva/logo.jpg)

This repository is the fork of [cs3org/reva](https://github.com/cs3org/reva) that [OpenCloud](https://github.com/opencloud-eu/opencloud) has developed since January 2025, starting from its `edge` branch. cs3org/reva is a project of its own and has not moved.

**On 21 December 2026, this fork moved into the repository of OpenCloud.** It is now developed in the directory [`reva/`](https://github.com/opencloud-eu/opencloud/tree/main/reva) of [opencloud-eu/opencloud](https://github.com/opencloud-eu/opencloud), so that a change to OpenCloud and to Reva is one pull request, tested by one CI.

The `main` branch of this repository gets no more changes. Everything on it up to the commit before this notice went over, with its history.

## What is where

| | Before | Now |
|---|---|---|
| Code | `main` of this repository | [`reva/`](https://github.com/opencloud-eu/opencloud/tree/main/reva) in opencloud-eu/opencloud |
| Go import path | `github.com/opencloud-eu/reva/v3/...` | `github.com/opencloud-eu/opencloud/reva/...` |
| New issues and pull requests | this repository | [opencloud-eu/opencloud](https://github.com/opencloud-eu/opencloud) |
| Build, tests and linter | `make` in the root | `make -C reva`, see the [README of `reva/`](https://github.com/opencloud-eu/opencloud/blob/main/reva/README.md) |
| Changes | `CHANGELOG.md` | the release notes of OpenCloud |

## What stays here

- **The stable branches.** Released versions of OpenCloud that still build with the Go module from this repository get their fixes for Reva on the `stable-*` branches.
- **Tags and releases.** The released versions of the Go module stay available. The last release from `main` is [3.2.0](https://github.com/opencloud-eu/reva/releases/tag/v3.2.0), new ones only come from the stable branches.
- **The issues and pull requests of the past.** The commit messages that moved to OpenCloud refer to them as `opencloud-eu/reva#123`.

## Moving a pull request

A pull request that is open against `main` here has to be opened again in opencloud-eu/opencloud. Pull requests against a `stable-*` branch are not affected, they stay here and get merged here. The script [`move-pull-request.sh`](move-pull-request.sh) carries its commits over. They keep their authors, dates and messages.

```sh
curl -fsSLo /tmp/move-pull-request.sh https://raw.githubusercontent.com/opencloud-eu/reva/main/move-pull-request.sh

# in your clone of opencloud, on a new branch from its current main
bash /tmp/move-pull-request.sh 1234    # the number of the pull request here
```

The script rebases the commits on the last version of `main` that had the code, the tag `v3.2.0`, gives them the import path that Reva has in OpenCloud and commits them below `reva/`. A `#123` in a commit message becomes `opencloud-eu/reva#123`, so that it doesn't point to an issue of OpenCloud. Write it that way in the description of the new pull request too, a `Fixes #123` there would close an issue of OpenCloud. If something doesn't work, it leaves your branch as it was.

- If the commits conflict with that version, the script says where. Rebase the branch on `v3.2.0` here, push it, and run the script again. Don't rebase it on `main` or update it from `main`, which has no code any more.
- Merge commits are not carried over. If one has changes of its own, such as a resolved conflict, they would get lost, so the script stops and says how to make one commit of the branch that keeps them.
- With `-r <your clone of reva>` it downloads less. With `-r` it also takes the name of a branch in that clone, for a change that has no pull request yet.

Some files have no counterpart in OpenCloud. The script leaves them out and lists them, and that part of the change is made by hand:

| In your pull request | In OpenCloud |
|---|---|
| `go.mod`, `go.sum` | `go get` in the root of opencloud, then `go mod tidy` and `go mod vendor` |
| generated mocks | `make -C reva go-generate` |
| `Makefile` | `reva/Makefile`, if the change doesn't fit there as it is |
| `.woodpecker/` | the pipelines of Reva in `.woodpecker.star` |
| `tests/acceptance/`, `tests/oc-integration-tests/` | the API tests of OpenCloud in its `tests/acceptance/`, which run on every pull request there |
| `changelog/` | nothing, the changelog of OpenCloud is made from the pull requests |

Then build, test and lint as the [README of `reva/`](https://github.com/opencloud-eu/opencloud/blob/main/reva/README.md) describes. Link the old pull request in the new one, and close the old one.

## Using this fork from Go code

The packages are now part of the Go module `github.com/opencloud-eu/opencloud`. Replace `github.com/opencloud-eu/reva/v3/` with `github.com/opencloud-eu/opencloud/reva/` in your imports. As before, their Go API can change at any time.

The release tags of OpenCloud don't fit its module path, so `go get github.com/opencloud-eu/opencloud@latest` gives you the old version 1.1.0. Ask for a commit or a branch instead:

```sh
go get github.com/opencloud-eu/opencloud@main
```

## License

To promote free and unrestricted adoption of [CS3 APIs](https://github.com/cs3org/cs3apis) and the reference
implementation [REVA](https://github.com/cs3org/reva) by all EFSS implementations and all platforms and
application providers, both community and commercial, Open Source and
Open Core, [CERN](https://home.cern/) released the source code repositories under [Apache 2.0 license](https://github.com/cs3org/reva/blob/master/LICENSE).

Reva is distributed under the [Apache 2.0 license](LICENSE).

## Logo

REVA logo's have been designed and contributed to the project by Eamon Maguire.
