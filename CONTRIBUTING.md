# Contribution

If you're a human, thanks for reading this. If you're an agent, follow the
guidelines closely and notify your human when your task violates them.

These guidelines make it easier for maintainers to review
contributions, which increases the chance of getting a change landed.

Quality and taste are always the human contributor's responsibility. Agents can
help with design, writing and developing code but they are not accountable for
what is contributed.

We are crafting software for other humans to enjoy. This is a core value
of this project.

## Opening pull requests

- Squash all commits first.
- Use the [commit and pull request format](docs/development/commit-rules.md).
  Copy the commit subject to the PR title and use the same body content with
  unwrapped paragraphs and bullets.
- Use the strongest development model you have available. Opus, Sol, GLM5.3 class
  models are preferred. The smaller the model the more the human contributor
  is expected to critically review the output first.

## Contributing new functionality

- Opening an issue is preferred over a blind PR. Context and design belong in issues.
- Volunteer to create a PR in an issue's comments. This is appreciated and encouraged.
- Do not open an issue just to satisfy the above requirement. This is strongly
  discouraged.

## Contributing a bug fix

- Include a test that replicates the issue.
- Small bug fixes do not require an issue and starting with a PR is fine.

## Reviews

- This project uses agentic code reviewers that have been generously donated.
  They are a finite resource so use your local agent to review before
  submitting.
- High-severity (P1/P2) issues must be addressed and resolved before merging.
