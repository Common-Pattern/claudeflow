# claudeflow

## claudeflow is a per-repository system

One claudeflow serves one repository. Each repository that uses it has its own
`claudeflow.yaml`, committed on that repository's integration branch, its own
`claudeflow serve` process, its own state directory, and its own resources:
slots, Compose projects, sandbox images, bakes, Actions runners and sprites.
Several repositories served from one host share nothing through claudeflow
except the host itself and accounts the operator owns, such as gh's login or a
Fly organization.

Every design decision, now and in future, must respect this:

- Configure a repository's behaviour in its `claudeflow.yaml`. Do not use a
  host-wide file, a registry of projects, or a central daemon that serves
  several repositories.
- Name every external resource claudeflow creates for the repository it
  belongs to (for example `cf-<owner>-<name>-…` sprites), and touch only your
  own. Reaping, tidying and reconciling never reach another repository's
  resources.
- Use repository-level APIs, not organization-level ones. For example,
  register Actions runners on the repository, not on the organization or in a
  runner group, so that a repository's runners can take only its jobs.
- Prefer credentials the operator already has, such as gh's login, over
  tokens kept in claudeflow's own files.
- When something would be easier as a shared, cross-repository service, find
  the per-repository design instead. If there truly is none, ask before
  building the shared one.
