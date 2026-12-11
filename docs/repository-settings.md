# Hosted repository settings

These settings complement the versioned files. A Git clone does not carry GitHub
repository settings or app installations; maintainers must verify them when
moving or recreating the repository.

## Pull requests and features

The baseline follows the inspected settings of `stokaro/ptah` on 2026-11-28:
squash merging only, automatic deletion of merged head branches, suggested
branch updates, and no automatic merge. Issues and Discussions are enabled;
Wiki and the repository Projects tab are disabled. Documentation belongs in
Git and delivery tracking uses the existing issue hierarchy and milestones.

Do not enable Pages merely to mirror another repository. This project has no
published documentation site or site build yet. Release automation likewise
belongs to the packaging and release stories.

## Default branch gate

The default branch is `master`. The intended protection requires a pull request,
the aggregate status check named `CI`, and resolution of review conversations.
Do not require a fixed reviewer count for a repository that may have one active
maintainer. Block force pushes and branch deletion; do not enable automatic merge.

Configure the required status after the first successful run publishes that
check name. The aggregate fails if any required job failed, was cancelled, or
was skipped. Review the latest PR commit's checks before merging. A successful
run on an older revision does not qualify its replacement.

This branch policy is a goplsd decision. Ptah's branch-protection endpoint was
not accessible through the research connection, so the project does not claim
that its protection rules were copied or that Ptah has no protection.

## Security and dependency automation

Enable private vulnerability reporting and the dependency graph. Keep dependency
alerts enabled. The [security policy](../.github/SECURITY.md) and issue-template
contact link direct sensitive reports to the private reporting flow.

Renovate is the single dependency-update bot configured in this repository.
Its existing GitHub App was visible in this repository's installed-app list on
2026-11-28; no new app installation or expanded organization access was needed.
The [configuration](../renovate.json) becomes the default-branch policy after its
PR is merged. App presence does not prove that the first scheduled update has
run. Keep bot automerge disabled and review changes through the same CI gate.

The app is installed for all repositories of the organization. Mend's hosted app
starts such repositories in
[silent mode](https://docs.renovatebot.com/mend-hosted/hosted-apps-config/):
it looks for updates but opens no pull request and no Dependency Dashboard
issue. The configuration file cannot change that. An organization administrator
switches this repository to interactive mode in the Mend Developer Portal. The
Dependency Dashboard issue that appears afterwards shows that the bot is active.

Dependabot alerts remain useful alongside Renovate. Separate Dependabot version
and security-update PR automation is not enabled, avoiding competing update PRs.
The weekly [vulnerability workflow](../.github/workflows/security.yml) is
independent of either update bot.

The workflows use read-only permissions, action commit pins, and checkout
without retained Git credentials. The one exception is the manually dispatched
[release publication](releases.md#publishing-a-release), whose single job
receives `contents: write` from the built-in workflow token to create the tag
and the release. No stored publishing token, third-party service credential,
deployment environment, or service-installation secret is required.
