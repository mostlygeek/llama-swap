# git commit rules

- Run `gofmt -w <file>` before committing to fix any formatting
- When referencing issues use "fix: #123", "update: #123"
- Use "fix" when the branch resolves an issue or update when the branch only contributes to it
- Hardwrap commit messages to 80 characters wide

Use this format for commit messages:

```
internal/server: short clear description of change

Add new feature that implements functionality X and Y.

- key change 1
- key change 2
- key change 3

fix: #123
update: #456
```
