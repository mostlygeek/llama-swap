# Commit messages and pull request descriptions

Run `gofmt -w <file>` on changed Go files before committing.

## Shared format

- Start with `<leaf-folder>: <imperative summary>`. Use the final segment of
  the main folder's path, such as `auth`, `config`, or `server`.
- Open with one plain sentence that says what changed and why. Start with a
  concrete verb such as `Update`, `Reject`, or `Allow`. Add a second sentence
  only when readers need more context to understand the change.
- Use `- <component>: <short change>` bullets for key changes. Start each
  change with a concrete verb, as in `- server: add /api/resource route`.
  Skip changes already covered by the subject or paragraph.
- Omit test additions, test results, and verification details from both
  commit messages and pull request descriptions.
- Put plain-text issue or PR references on separate lines after a blank line. Use
  `fix #123` if the change resolves the referenced work and `update: #456` if
  it contributes to it. Omit this block when there are no references.
- Leave a blank line and finish with `ai: <model>`, such as `ai: opus 5.5`
  or `ai: glm 4.3`. Use `ai: none` when no model was used.

For a **commit**, leave a blank line after the subject and wrap the body at 72
columns. Indent the continuation of a wrapped bullet by two spaces.

For a **pull request**, use the subject as the title and start the description
with the opening paragraph. Keep each paragraph and each bullet on a single
source line, with blank lines between blocks. GitHub handles the visual wrapping.
Keep this formatting even when GitHub uses the description for a squash commit.
With `gh pr create`, pass `--title` and `--body-file` explicitly so `--fill`
doesn't carry over the wrapped commit body.

## Examples from merged pull requests

### A fix with a linked issue

The Playground model picker fix used a full path in its title and backticks
around its issue reference. The same change fits this format.
[PR #1501](https://github.com/mostlygeek/llama-swap/pull/1501)

**Commit message**

```text
playground: keep embeddings and rerankers out of chat matches

Exclude embedding and reranking models from suggested chat matches so
users are less likely to get unusable replies from pooling models.

- ui: add capability exclusions to the model matcher

fix #1500

ai: glm 5.3
```

**Pull request title**

```text
playground: keep embeddings and rerankers out of chat matches
```

**Pull request description**

```text
Exclude embedding and reranking models from suggested chat matches so users are less likely to get unusable replies from pooling models.

- ui: add capability exclusions to the model matcher

fix #1500

ai: glm 5.3
```

### A change that contributes to an issue

The grant hooks PR contributed to #1387. The follow-up resolved it.
[Grant hooks PR #1492](https://github.com/mostlygeek/llama-swap/pull/1492),
[Follow-up PR #1497](https://github.com/mostlygeek/llama-swap/pull/1497)

```text
auth: add request-based grant hooks

Add request-based grant hooks so operators can assign grants based on
the source IP, API key name, or request headers.

- config: validate grant rules at load time
- ui: add Incognito mode to privacy settings
- docs: document grant hooks in the schema and API keys guide

update: #1387

ai: opus 5.5
```

### A small change without a linked issue

The subject identifies the only changed component, so this example omits
the component list. `ai: none` illustrates the format. The original PR did
not disclose model use.
[PR #1455](https://github.com/mostlygeek/llama-swap/pull/1455)

```text
chart: fix the Kubernetes example link in the README

Remove an extra `../` so the link stays inside the repository.

ai: none
```
