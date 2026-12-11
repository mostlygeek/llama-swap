Rules:

- releases are tagged commits off the `main` branch
- version numbers are sequential like v1, v2, ... v255
- each release entry is its own file named `changelog/v<version>.md`,
  for example `changelog/v255.md`, starting with the H2 heading below
- determine the changes from the HEAD of `main` to the last release tag
- read each commit's full message and its pull request description; use them
  to write one sentence (25 words or fewer) on the user-visible effect; for
  fixes, name the symptom the user saw
- for each landed commit, credit the contributor with a link to their GitHub
  profile, e.g. `[@username](https://github.com/username)`
- summary for the release by following the template example below
  - a H2 heading with the version number and date
  - a single short summary line right after the heading, on its own line;
    the website parses this line as the release description, so keep it to
    one plain sentence with no markdown and nothing else in that paragraph
  - a placeholder for `> maintainer notes`
  - entries grouped under `### Features`, `### Fixes`, and a heading per
    standalone tool (e.g. `### kubeswap`); omit empty groups
  - user-visible changes first, internal or tooling changes last
  - one line per commit in the format
    `- **Short title**: sentence. [#N](pr-url) [@user](profile-url)`
  - the short title is a few plain words, without the package prefix
    (`internal/auth:`) from the commit subject

Template Example:

```
## v255 (Jan 2, 2026)

A very short one line summary of the key changes in this release.

> maintainer notes

----

### Features

- **Short title**: one sentence on the user-visible effect. [#1](https://github.com/mostlygeek/llama-swap/pull/1) [@contributor](https://github.com/contributor)

### Fixes

- **Short title**: the symptom that was fixed. [#2](https://github.com/mostlygeek/llama-swap/pull/2) [@contributor](https://github.com/contributor)

### Other

- **Short title**: one sentence on the change. [#3](https://github.com/mostlygeek/llama-swap/pull/3) [@contributor](https://github.com/contributor)
```
