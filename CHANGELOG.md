# Changelog

## [v0.9.1](https://github.com/k1LoW/norman/compare/v0.9.0...v0.9.1) - 2027-01-02

### Fix bug 🐛
- fix: keep the path w.ledger gives stable across retries by @k1LoW in https://github.com/k1LoW/norman/pull/68
### Dependency Updates ⬆️
- chore(deps): bump github.com/hajimehoshi/ekuma from 0.5.2 to 0.6.1 in the dependencies group by @dependabot[bot] in https://github.com/k1LoW/norman/pull/62
- chore(deps): bump golang.org/x/text from 0.14.0 to 0.39.0 by @dependabot[bot] in https://github.com/k1LoW/norman/pull/64
### Other Changes
- fix: read the ledger through one git kept open per repository by @k1LoW in https://github.com/k1LoW/norman/pull/66

## [v0.9.0](https://github.com/k1LoW/norman/compare/v0.8.0...v0.9.0) - 2026-12-29

### New Features 🎉
- feat: park a job that waits long for a human answer by @k1LoW in https://github.com/k1LoW/norman/pull/60

## [v0.8.0](https://github.com/k1LoW/norman/compare/v0.7.0...v0.8.0) - 2026-12-28

### New Features 🎉
- feat: park a job that waits long in external by @k1LoW in https://github.com/k1LoW/norman/pull/58
- feat: add --clean to norman stop by @k1LoW in https://github.com/k1LoW/norman/pull/57

## [v0.7.0](https://github.com/k1LoW/norman/compare/v0.6.1...v0.7.0) - 2026-12-23

### New Features 🎉
- feat: let several machines share one ledger through its mirror by @k1LoW in https://github.com/k1LoW/norman/pull/41
- feat: let a workflow wait for whichever of several things happens first by @k1LoW in https://github.com/k1LoW/norman/pull/44
### Fix bug 🐛
- fix: keep a job from starting while norman stop cancels its issue by @k1LoW in https://github.com/k1LoW/norman/pull/47
- fix: release the subject claim of an issue stopped before its job started by @k1LoW in https://github.com/k1LoW/norman/pull/51
### Dependency Updates ⬆️
- chore(deps): bump Songmu/tagpr from 1.22.0 to 1.22.1 in the dependencies group by @dependabot[bot] in https://github.com/k1LoW/norman/pull/53
### Other Changes
- fix: list checked in the step.started event schema by @k1LoW in https://github.com/k1LoW/norman/pull/52

## [v0.6.1](https://github.com/k1LoW/norman/compare/v0.6.0...v0.6.1) - 2026-12-20

## [v0.6.0](https://github.com/k1LoW/norman/compare/v0.5.1...v0.6.0) - 2026-12-17

### New Features 🎉
- feat: let a running job be told something new with norman tell by @k1LoW in https://github.com/k1LoW/norman/pull/37

## [v0.5.1](https://github.com/k1LoW/norman/compare/v0.5.0...v0.5.1) - 2026-12-16

### Dependency Updates ⬆️
- chore(deps): bump github.com/hajimehoshi/ekuma from 0.5.0 to 0.5.2 in the dependencies group by @dependabot[bot] in https://github.com/k1LoW/norman/pull/32
### Other Changes
- fix: reclaim a finished job's scratch files by @k1LoW in https://github.com/k1LoW/norman/pull/35

## [v0.5.0](https://github.com/k1LoW/norman/compare/v0.4.2...v0.5.0) - 2026-12-15

### New Features 🎉
- feat: let an agent step choose its claude model by @k1LoW in https://github.com/k1LoW/norman/pull/30

## [v0.4.2](https://github.com/k1LoW/norman/compare/v0.4.1...v0.4.2) - 2026-12-12

### Fix bug 🐛
- fix: keep the ledger's hooks pointing at a norman that exists by @k1LoW in https://github.com/k1LoW/norman/pull/28

## [v0.4.1](https://github.com/k1LoW/norman/compare/v0.4.0...v0.4.1) - 2026-12-11

### Fix bug 🐛
- fix: rewind a retry to the step failure the workflow caught before it failed by @k1LoW in https://github.com/k1LoW/norman/pull/26

## [v0.4.0](https://github.com/k1LoW/norman/compare/v0.3.0...v0.4.0) - 2026-12-10

### New Features 🎉
- feat!: accept any text as a job subject and take the body through -m or -F by @k1LoW in https://github.com/k1LoW/norman/pull/21
### Fix bug 🐛
- fix: split the largest pane of a job's tab so its panes stay balanced by @k1LoW in https://github.com/k1LoW/norman/pull/22

## [v0.3.0](https://github.com/k1LoW/norman/compare/v0.2.1...v0.3.0) - 2026-12-10

### New Features 🎉
- feat: add norman clean to tear down failed and canceled jobs by @k1LoW in https://github.com/k1LoW/norman/pull/17
### Fix bug 🐛
- fix: let a retried agent step start while the failed attempt's claude is still open by @k1LoW in https://github.com/k1LoW/norman/pull/18

## [v0.2.1](https://github.com/k1LoW/norman/compare/v0.2.0...v0.2.1) - 2026-12-10

### Other Changes
- fix: type a leading slash command before submitting a long step prompt by @k1LoW in https://github.com/k1LoW/norman/pull/14

## [v0.2.0](https://github.com/k1LoW/norman/compare/v0.1.0...v0.2.0) - 2026-12-09

### New Features 🎉
- feat: run workers in auto mode by default by @k1LoW in https://github.com/k1LoW/norman/pull/8
### Other Changes
- fix!: keep an idle norman wait from waking the desk without losing items by @k1LoW in https://github.com/k1LoW/norman/pull/10

## [v0.1.0](https://github.com/k1LoW/norman/compare/v0.0.1...v0.1.0) - 2026-12-09

### Other Changes
- feat: add the norman-new and norman skills by @k1LoW in https://github.com/k1LoW/norman/pull/5
- docs: bring the README in line with norman init and the current commands by @k1LoW in https://github.com/k1LoW/norman/pull/7

## [v0.0.1](https://github.com/k1LoW/norman/commits/v0.0.1) - 2026-12-09

### New Features 🎉
- feat!: set up the working repo with norman init and relay main to GitHub by @k1LoW in https://github.com/k1LoW/norman/pull/2
- feat: let workers run work in the background by @k1LoW in https://github.com/k1LoW/norman/pull/4
### Other Changes
- docs: check factory.json permissions when writing a workflow by @k1LoW in https://github.com/k1LoW/norman/pull/3
