# Contributing

MailRules does not accept outside pull requests for now. Pull requests from outside the team are closed without review.

Bug reports and ideas are welcome: open an issue on GitHub with what you did, what you expected and what happened instead. Never paste passwords, API keys or the contents of your emails into an issue.

Security problems: do not open a public issue. Report them privately with "Report a vulnerability" on the repository's Security tab.

Everyone taking part in issues and discussions follows the [code of conduct](CODE_OF_CONDUCT.md). Report a problem to support@mailrules.app.

## Where CI runs

Every job of every GitHub Actions workflow in this repository (`ci.yml`, `release.yml`, `verify-release.yml`) runs on GitHub-hosted runners, never on self-hosted ones. That includes the macOS and Linux arm64 release checks.

Tilak decided this on 17 December 2026 (MAI-340). The repository is public, and a self-hosted runner on a public repository would run code from fork pull requests on the maintainers' own machines. Do not move a job to a self-hosted runner.
