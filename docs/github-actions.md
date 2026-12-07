# Running spotexec from GitHub Actions

A GitHub Actions job can run `sx` the same way your laptop does. The job runs on a small GitHub-hosted runner, checks out the code and runs `sx test-all`. The heavy work goes to a warm pool of Spot VMs shared by every CI job, and output and the exit code come back to the job. The GitHub runner is only a thin client.

This page is written for whoever sets that up, a person or a coding agent, and follows the order the work is done in. It covers what works as it stands, the one thing every CI job has to share for the pool to stay warm, and what CI jobs can't coordinate between themselves.

- [How it fits together](#how-it-fits-together)
- [Before you start](#before-you-start)
- [1. Create a CI identity](#1-create-a-ci-identity)
- [2. Give CI access to AWS](#2-give-ci-access-to-aws)
- [3. Write the CI runner config](#3-write-the-ci-runner-config)
- [4. Store the secrets](#4-store-the-secrets)
- [5. Write the workflow](#5-write-the-workflow)
- [6. Verify it](#6-verify-it)
- [Many pull requests, one pool](#many-pull-requests-one-pool)
- [Operating the CI pool](#operating-the-ci-pool)
- [Security](#security)
- [Troubleshooting](#troubleshooting)
- [What not to do](#what-not-to-do)
- [Checklist for an agent](#checklist-for-an-agent)

## How it fits together

```
GitHub-hosted runner (ubuntu-latest)            Spot VMs (owner: the CI identity)
────────────────────────────────────            ─────────────────────────────────
actions/checkout                                VM 1: slots 1..4  ◀── PR #12 job
configure-aws-credentials (OIDC) ─▶ EC2 API     VM 2: slots 1..4  ◀── PR #15 job, PR #19 job
restore CI identity into SPOTEXEC_CONFIG_DIR        (found by EC2 tags, claimed on the VM)
sx test-all ──────────── SSH ────────────────▶  sync, deps, run, results back
```

Nothing new runs anywhere. Each CI job is a spotexec client like a laptop:

- **AWS credentials** come from the environment. spotexec reads `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` when the runner has no `profile`, and `aws-actions/configure-aws-credentials` sets exactly those.
- **The config** lives wherever `SPOTEXEC_CONFIG_DIR` points: `config.toml`, `owner-id` and the SSH key in `keys/`.
- **VMs end themselves.** A cancelled, failed or killed CI job can't leave anything billing: each VM powers off after `idle_timeout` without work, as it does for a laptop.

The one thing that needs deliberate setup is **identity**. A spotexec machine is its `owner-id` and its SSH key. VMs are tagged with the owner ID of the machine that launched them, a machine only uses its own VMs, and a VM accepts only the SSH key it was launched with. A fresh GitHub runner has neither file, so by default it would make a new owner ID and key, find none of the warm VMs, launch its own, and leave that VM idling for `idle_timeout` after one job. Every CI job therefore restores **the same** owner ID and SSH key from secrets. They then form one "CI machine", and every job sees and shares the same VMs.

This is the same mechanism as sharing VMs between two of your own machines (see [Known limits](architecture.md#known-limits)): copy `owner-id` and the key in `keys/`.

**Not covered here:** registering spotexec VMs as self-hosted GitHub Actions runners, where GitHub sends a job to a VM. That needs a service that receives GitHub's webhooks and launches VMs for queued jobs, and spotexec has no such service by design. Tools built for that (RunsOn, philips-labs' `terraform-aws-github-runner`, actions-runner-controller) cover it.

### When it pays

- **Speed.** Warm 8-vCPU (or larger) VMs, a warm dependency cache and a warm project container, instead of a cold 2- or 4-vCPU hosted runner that installs everything each time. A suite CI shards six ways can run as one `exclusive` job on one warm VM ([run the whole suite on one warm VM](tuning.md#run-the-whole-suite-on-one-warm-vm-not-sharded-like-ci)).
- **Cost, only sometimes.** GitHub still bills the thin runner's minutes while it waits for `sx`, so the hosted-runner bill doesn't shrink. It's cheaper when it replaces GitHub's larger paid runners, or when your Spot VMs are already warm for your agents' work. Public repositories get standard hosted runners free, so for them it's only the Spot bill.
- **Parity with local runs.** CI runs the same tasks in the same project container as `sx` on your laptop, so "passes locally, fails in CI" narrows to real differences.

## Before you start

Have these in place, or settle them with the repository owner first:

1. **The project already works with `sx` from a laptop.** `.spotexec.toml` and `.spotexec/Dockerfile` are committed, and the checks CI should run pass as `sx` tasks (for example `sx test-all`, `sx verify`). If not, do that first ([Tuning a real project](tuning.md)). CI adds nothing a laptop run doesn't already need.
2. **An AWS account** where you can create an IAM role, and that has room in its Spot vCPU quota. CI shares that quota with every other spotexec machine in the account ([Several machines, one Spot quota](scaling.md#several-machines-one-spot-quota)).
3. **Admin rights on the GitHub repository**, to add secrets and an OIDC trust.
4. **A spotexec install** on the machine you work from (`brew install daintreehq/tap/spotexec`), for printing the IAM policy and for watching the CI pool later.

Decisions to make (an agent should ask the owner, not guess):

| Decision | Recommended default | Why it matters |
| --- | --- | --- |
| Which regions | A short list near GitHub's runners, such as `["us-east-1", "us-east-2", "us-west-2"]` | Every run makes several SSH round trips from the GitHub runner. With `["all"]`, a cheap region on another continent can still win. |
| `max_instances` | 2 to 4 | The most VMs CI may run at once. It is also the main guard against over-launching when many pull requests push together ([below](#many-pull-requests-one-pool)). |
| VM size | `vcpus = 8` | The same shape as the default laptop fleet; larger only if one task needs it. |
| `idle_timeout` | `10m` (the default) | How long a VM waits for the next job before ending. Longer keeps the pool warm between pushes and bills idle time. |
| Which jobs move | The heavy ones: the test suite, type checks, builds | Lint and small checks often finish on the hosted runner before a sync would. |
| Separate from the laptop pool | Yes | CI gets its own owner ID, so CI and your agents never compete for slots and CI's spending shows up separately. |

## 1. Create a CI identity

Make a new owner ID and SSH key that belong to CI alone. Don't reuse your laptop's: CI and your agents would then share one pool and compete for slots, and anyone who can read the repository's secrets could reach your laptop's VMs.

Don't run `spotexec setup` for this. Setup creates an IAM user and rewrites the `spotexec` profile in `~/.aws`, which on your laptop would replace your own key. Create the two files by hand:

```sh
CI_DIR="$HOME/.config/spotexec-ci"                 # a local copy, for operating the CI pool later
mkdir -p "$CI_DIR/keys" && chmod 700 "$CI_DIR" "$CI_DIR/keys"
uuidgen | tr 'A-Z' 'a-z' > "$CI_DIR/owner-id"      # a random UUID, as spotexec would make
ssh-keygen -q -t ed25519 -N '' -C spotexec -f "$CI_DIR/keys/id_ed25519"
chmod 600 "$CI_DIR/owner-id" "$CI_DIR/keys/id_ed25519"
```

The key must have no passphrase: spotexec passes it to `ssh` with no agent. Keep `$CI_DIR` private. It is what lets you see and stop CI's VMs from your own machine ([Operating the CI pool](#operating-the-ci-pool)).

## 2. Give CI access to AWS

Use GitHub's OIDC sign-in, so no long-lived AWS key is stored in GitHub. A GitHub job asks AWS for short-lived credentials for a role that trusts your repository.

**The OIDC provider.** Once per AWS account, if it isn't there already (`aws iam list-open-id-connect-providers`):

```sh
aws iam create-open-id-connect-provider \
  --url https://token.actions.githubusercontent.com \
  --client-id-list sts.amazonaws.com
```

**The role.** Its trust policy lets only your repository's workflows assume it. Replace `ACCOUNT_ID`, `ORG` and `REPO`:

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Principal": { "Federated": "arn:aws:iam::ACCOUNT_ID:oidc-provider/token.actions.githubusercontent.com" },
    "Action": "sts:AssumeRoleWithWebIdentity",
    "Condition": {
      "StringEquals": { "token.actions.githubusercontent.com:aud": "sts.amazonaws.com" },
      "StringLike":   { "token.actions.githubusercontent.com:sub": "repo:ORG/REPO:*" }
    }
  }]
}
```

`repo:ORG/REPO:*` allows every branch, tag and pull request of that repository. To narrow it, use the subject forms GitHub documents (for example `repo:ORG/REPO:pull_request` and `repo:ORG/REPO:ref:refs/heads/develop`, as a list).

```sh
aws iam create-role --role-name spotexec-ci \
  --assume-role-policy-document file://trust.json \
  --max-session-duration 14400                       # 4 hours; see below
spotexec setup --print-policy > spotexec-policy.json
aws iam put-role-policy --role-name spotexec-ci \
  --policy-name spotexec --policy-document file://spotexec-policy.json
```

`--print-policy` prints the same policy `spotexec setup` puts on a machine's IAM user ([Grant permissions](aws.md#3-grant-permissions)). Every change it allows to an existing resource is limited to resources tagged `spotexec-owner`, and it covers the price lookups that picking a region needs. Its `iam:GetUser` statement only applies to IAM users and does nothing on a role. When a new spotexec version needs more permissions, print the policy again and re-run `put-role-policy`.

**Session length.** The credentials a job gets expire after `role-duration-seconds` (one hour by default), and spotexec needs them for the whole job: to launch a VM when a slot frees late, to replay a run whose Spot VM was reclaimed, and to find VMs. Set the role's `--max-session-duration` and the workflow's `role-duration-seconds` to at least the longest job's `timeout-minutes`.

**Without OIDC.** If you can't use OIDC, create an IAM user under `/spotexec/` with the same inline policy and an access key, and store the key as the secrets `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`. spotexec reads them from the environment the same way. The key never expires, so rotate it yourself.

## 3. Write the CI runner config

This is a global config, like `~/.config/spotexec/config.toml`, kept for CI. Commit it to the repository, at `.github/spotexec/config.toml` for example: it holds no secrets, and changes to it get reviewed like any other change to CI.

```toml
version = 1
default_pool = ["ci"]

[runners.ci]
type = "aws-spot"
regions = ["us-east-1", "us-east-2", "us-west-2"]   # or ["all"] with exclude_regions
vcpus = 8
min_memory_gib = 16                                  # 2 GiB per vCPU; raise for memory-hungry suites
max_slots = 2                                        # shared jobs per VM; an exclusive task takes the whole VM
max_instances = 3                                    # the most VMs CI runs at once
idle_timeout = "10m"
max_lifetime = "6h"
cache_bucket = "auto"                                # a cache bucket per region
```

Rules for this file:

- **No `profile` key.** With `profile` set, spotexec reads that AWS profile and ignores the environment, and there is no profile on a GitHub runner. A config copied from a laptop where `spotexec setup` ran has `profile = "spotexec"`: delete it.
- **Name the regions.** Use `regions`, or `region` for one region. Without either, the region comes from `AWS_REGION`, which `configure-aws-credentials` sets to whatever its `aws-region` input says. That input is only where the job signs in, and with `regions` set it doesn't affect where VMs launch ([Let spotexec pick the region](aws.md#let-spotexec-pick-the-region)).
- **Keep `cache_bucket = "auto"` with several regions.** The dependency cache and the project's container images are kept per region, so the first run in a new region starts cold. The launch ranking already allows for that.
- **Keep `ssh_cidr` at its default** unless you route CI through fixed addresses. GitHub-hosted runners connect from large, changing address ranges, and the VMs take only key logins as the runner user anyway ([SSH exposure](aws.md#ssh-exposure)).
- **Leave out `min_instances`.** A warm floor holds only while `spotexec daemon` runs, and CI jobs don't run it.

Every other key works as on a laptop ([`aws-spot` runners](configuration.md#aws-spot-runners)). The project's own `.spotexec.toml` (tasks, deps, container) applies unchanged.

## 4. Store the secrets

In the repository's settings, under Secrets and variables, then Actions:

| Name | Kind | Value |
| --- | --- | --- |
| `SPOTEXEC_CI_OWNER_ID` | secret | The contents of `$CI_DIR/owner-id`. Not sensitive by itself, but keep it with the key. |
| `SPOTEXEC_CI_SSH_KEY` | secret | The contents of `$CI_DIR/keys/id_ed25519`, the private key, with its final newline. |
| `SPOTEXEC_CI_ROLE_ARN` | variable | `arn:aws:iam::ACCOUNT_ID:role/spotexec-ci`. |

With the `gh` CLI:

```sh
gh secret set SPOTEXEC_CI_OWNER_ID < "$CI_DIR/owner-id"
gh secret set SPOTEXEC_CI_SSH_KEY  < "$CI_DIR/keys/id_ed25519"
gh variable set SPOTEXEC_CI_ROLE_ARN --body "arn:aws:iam::ACCOUNT_ID:role/spotexec-ci"
```

The public key isn't stored: the workflow derives it with `ssh-keygen -y`.

## 5. Write the workflow

A complete workflow: one job for the test suite and one for the type check, sharing the pool.

```yaml
name: CI

on:
  pull_request:
  push:
    branches: [develop, main]

permissions:
  id-token: write      # the OIDC token for AWS
  contents: read

concurrency:
  group: ci-${{ github.ref }}
  cancel-in-progress: true     # a new push to a PR cancels its last run, and frees its slots

env:
  SPOTEXEC_VERSION: 0.15.0     # pin it; upgrade on purpose

jobs:
  checks:
    runs-on: ubuntu-latest
    timeout-minutes: 60
    # Pull requests from forks get no secrets or OIDC token: they take the plain job below.
    if: github.event_name == 'push' || github.event.pull_request.head.repo.full_name == github.repository
    strategy:
      fail-fast: false
      matrix:
        task: [test-all, typecheck]
    steps:
      - uses: actions/checkout@v4

      - uses: aws-actions/configure-aws-credentials@v4
        with:
          role-to-assume: ${{ vars.SPOTEXEC_CI_ROLE_ARN }}
          aws-region: us-east-1          # where the job signs in; VMs go where config.toml's regions say
          role-duration-seconds: 3600    # at least timeout-minutes

      - name: Install spotexec
        env:
          GH_TOKEN: ${{ github.token }}
        run: |
          d="$RUNNER_TEMP/spotexec-dl"
          gh release download "v$SPOTEXEC_VERSION" -R daintreehq/spotexec -D "$d" \
            -p "spotexec_${SPOTEXEC_VERSION}_linux_amd64.deb" -p checksums.txt
          (cd "$d" && sha256sum --check --ignore-missing checksums.txt)
          sudo apt-get install -y "$d/spotexec_${SPOTEXEC_VERSION}_linux_amd64.deb"
          spotexec --version

      - name: Restore the CI identity
        env:
          OWNER_ID: ${{ secrets.SPOTEXEC_CI_OWNER_ID }}
          SSH_KEY: ${{ secrets.SPOTEXEC_CI_SSH_KEY }}
        run: |
          dir="$RUNNER_TEMP/spotexec"
          mkdir -p "$dir/keys" && chmod 700 "$dir" "$dir/keys"
          cp .github/spotexec/config.toml "$dir/config.toml"
          printf '%s\n' "$OWNER_ID" > "$dir/owner-id"
          printf '%s\n' "$SSH_KEY" > "$dir/keys/id_ed25519"
          chmod 600 "$dir/owner-id" "$dir/keys/id_ed25519"
          ssh-keygen -y -f "$dir/keys/id_ed25519" > "$dir/keys/id_ed25519.pub"
          echo "SPOTEXEC_CONFIG_DIR=$dir" >> "$GITHUB_ENV"
          echo "SPOTEXEC_STATE_DIR=$RUNNER_TEMP/spotexec-state" >> "$GITHUB_ENV"

      - name: Run ${{ matrix.task }}
        run: sx --sync in --timeout 40m --queue-timeout 15m --events-file "$RUNNER_TEMP/sx-events.ndjson" ${{ matrix.task }}

      - name: Keep the run's events
        if: always()
        uses: actions/upload-artifact@v4
        with:
          name: sx-events-${{ matrix.task }}
          path: ${{ runner.temp }}/sx-events.ndjson
          if-no-files-found: ignore

  # Fork pull requests run the checks on the hosted runner, without spotexec.
  checks-fork:
    if: github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name != github.repository
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - run: npm ci && npm test        # the project's own commands
```

What each choice is for:

- **`--sync in`** sends the checkout and throws away the run's changes. The runner's checkout is discarded when the job ends, so writing back costs time for nothing. When the job needs files from the run, such as coverage or a build to upload, use `--pull 'coverage/'` and keep the default `--sync auto` ([write-back and artifacts](running.md#write-back-and-artifacts)).
- **`--timeout`** defaults to 5 minutes (or the project's `timeout`), which is too short for most suites. Set it per task in `.spotexec.toml` or on the command line, and keep the job's `timeout-minutes` above the run's timeout plus `--queue-timeout`.
- **`--queue-timeout`** is how long a run waits for a free slot when the pool is at `max_instances`. A run that waits too long exits `125`.
- **`--events-file`** keeps NDJSON events (`slot_acquired`, `sync_in`, `result`, warnings) for when a run needs explaining ([machine-readable events](agents.md#machine-readable-events)). The job's log already shows the command's own output and spotexec's one summary line.
- **`SPOTEXEC_STATE_DIR`** keeps local state (queue tickets, the launch ledger, `known_hosts`) in the job's temporary directory. It is thrown away with the job, and that's fine: nothing in it needs to persist across jobs. Don't cache it between jobs (see [What not to do](#what-not-to-do)).
- **`concurrency` with `cancel-in-progress`** stops a pull request's superseded runs. GitHub cancels the job, `sx` receives the signal, the remote command is stopped and its slot freed, so the next push gets the slot.
- **Task names** (`test-all`, `typecheck`) are tasks in `.spotexec.toml`. Any command works too: `sx --sync in npm test`.

### Falling back when spotexec itself fails

Exit code `125` means spotexec failed, not the code under test: no capacity, a quota refusal, SSH, the image ([exit codes](running.md#exit-codes)). To keep CI green-or-red on the code alone, run the check on the hosted runner when that happens:

```yaml
      - name: Run tests
        run: |
          set +e
          sx --sync in --timeout 40m test-all
          code=$?
          set -e
          if [ "$code" -eq 125 ]; then
            echo "::warning::spotexec could not run the tests (exit 125); running them on the hosted runner"
            npm ci && npm test
          else
            exit "$code"
          fi
```

Only do this when the hosted runner can actually run the check in time. Otherwise let the job fail with `125`, which points at the pool rather than the code.

## 6. Verify it

Do these in order, and stop at the first failure ([Troubleshooting](#troubleshooting)):

1. **Locally, with the CI identity.** From the repository, with AWS credentials for the CI role or an admin session:
   ```sh
   SPOTEXEC_CONFIG_DIR="$HOME/.config/spotexec-ci" SPOTEXEC_CONFIG="$PWD/.github/spotexec/config.toml" spotexec doctor
   ```
   It checks the config, credentials, regions, quota and the project container.
2. **One CI run.** Push a branch with the workflow and open a pull request. In the job log, the summary line names the runner and slot (`… on ci#1 …`). The first run boots a VM and builds the project container, so expect a few minutes before the command starts.
3. **A second run reuses the pool.** Push an empty commit (`git commit --allow-empty -m "ci: check pool reuse"`) within `idle_timeout` of the first run. In its events file, `slot_acquired` has no `scale_out` event before it and a short `waited_ms`, and the run starts within seconds. If it boots a new VM instead, the jobs don't share an identity (see [Troubleshooting](#troubleshooting)).
4. **The pool from your machine.**
   ```sh
   SPOTEXEC_CONFIG_DIR="$HOME/.config/spotexec-ci" SPOTEXEC_CONFIG="$PWD/.github/spotexec/config.toml" spotexec status
   ```
   It lists the CI VMs, their slots and what they cost.
5. **They end on their own.** About `idle_timeout` after the last CI run, `spotexec status` shows no VMs.

## Many pull requests, one pool

Every job with the restored identity shares the same VMs: it finds them by their EC2 tags, and claims a slot on the VM itself. Two jobs never get the same slot, and jobs from different pull requests run side by side, up to `max_slots` per VM. A sync sends only the files the slot is missing, so a slot that last held another pull request's checkout of the same repository receives little more than that pull request's changes.

What CI jobs **don't** share is the planning. On a laptop, every `sx` (every agent, every worktree) uses one state directory: a fair queue, the waiting demand, a ledger of launches under way, and the timing it has learned for how long a VM takes to boot and when busy slots free ([the pool design](POOL.md)). Each GitHub job starts with its own empty state directory and knows only about itself. So:

- **Bursts over-launch.** When ten pull requests push together and every slot is busy, each job decides for itself that it needs a VM. The logic that holds a launch because a slot is about to free sees only that job's own work, so it can't prevent this.
- **`max_instances` is a soft ceiling across jobs.** A job counts the fleet's VMs from EC2's tag listings, which lag a little. Two jobs launching at the same moment can both pass the check, so the fleet can briefly overshoot it.
- **No fairness across pull requests.** Whichever job finds a free slot first takes it. There's no shared order by priority or arrival.
- **Nothing is learned between jobs.** Every job uses the defaults, such as assuming a VM takes two minutes to come up, rather than what earlier launches measured.

How to live with that:

- **Set `max_instances`** to what you'll pay for at once. An extra VM from a burst runs its job and then ends after `idle_timeout`.
- **Use `concurrency` with `cancel-in-progress`**, so a pull request never holds slots for runs nobody will read.
- **Keep matrix fan-out small.** Two or three heavy jobs per push, rather than a dozen shards: one `exclusive` whole-suite task on a warm VM usually beats shards that each pay a cold start ([When sharding pays](scaling.md#when-sharding-pays)).
- **Give heavy and light work different `--priority` values** only if one job runs both. Priority orders the queue within one job's state, not across jobs.

For a handful of concurrent pull requests this works well. With many concurrent pushes it launches more VMs than it needs. Coordinating launches across CI jobs (shared launch reservations kept in EC2 tags or the S3 cache bucket, so it would still need no server) is not built.

## Operating the CI pool

Keep the CI identity in `$HOME/.config/spotexec-ci` on your own machine, as in step 1, and point spotexec at it with `SPOTEXEC_CONFIG_DIR`. With AWS credentials that can see the account (your admin session, or `AWS_PROFILE` set to a profile with the spotexec policy):

```sh
export SPOTEXEC_CONFIG_DIR="$HOME/.config/spotexec-ci" SPOTEXEC_CONFIG="$PWD/.github/spotexec/config.toml"
spotexec status            # the CI pool: VMs, slots, cost
spotexec prices            # where the next CI VM would launch, and why
spotexec down              # end every CI VM now, and the runs on them
```

`spotexec status -A` from any machine in the account shows every machine's VMs, CI's under its owner ID.

**Rotating the SSH key.** A VM accepts only the key it was launched with. Generate a new key, update `SPOTEXEC_CI_SSH_KEY`, then either wait `idle_timeout` with no CI runs, or run `spotexec down` with the old identity. Until the old VMs end, new jobs can't reach them, and they launch new ones.

**Retiring CI.** Delete the role (or deactivate the IAM user's key), run `spotexec down` with the CI identity, and delete the two secrets and the variable.

**Upgrading spotexec.** Bump `SPOTEXEC_VERSION`, print the policy again and update the role (`put-role-policy`). The VMs need nothing: the helper uploads itself on first contact.

## Security

- **Fork pull requests get no secrets or OIDC token,** so they can't reach the pool. Don't work around that with `pull_request_target` and a checkout of the fork's code: that hands an outside contributor your AWS role and the pool's SSH key.
- **What a job can reach.** Anyone who can push a branch that triggers the workflow can run any command on the pool's VMs, and can read the SSH key secret into that job. That is no more than they could already do with CI, but it means the CI identity must never be your laptop's: the laptop's key would open its VMs, and their workspaces hold your uncommitted work.
- **The VMs hold no AWS credentials.** The role's credentials stay on the GitHub runner. The VMs get presigned URLs for the cache objects they need, as in the [security model](architecture.md#security-model).
- **Host keys.** Each job trusts a VM's host key on first contact (`StrictHostKeyChecking=accept-new`), because its state directory starts empty. A laptop does the same the first time it reaches a new VM.
- **The role is limited to spotexec's resources.** Every change it allows to an existing EC2 resource needs the `spotexec-owner` tag, and S3 and ECR access is limited to spotexec's own buckets and repositories. It can launch tagged VMs, up to the account's Spot quota, so keep `max_instances` and a quota you can afford.

## Troubleshooting

| Symptom | Cause | Fix |
| --- | --- | --- |
| Every run boots a new VM, and `spotexec status` shows several idle VMs after a burst | The jobs don't share one owner ID, or one SSH key | Check that the restore step writes `owner-id` and `keys/id_ed25519` into the directory `SPOTEXEC_CONFIG_DIR` names, and that the secrets hold the CI identity's files. |
| `no AWS sign-in`, or credential errors | `profile` is set in `config.toml`, or the OIDC step didn't run | Remove `profile` from the CI config. Check `permissions: id-token: write` and that the trust policy's `sub` pattern matches the repository. |
| Errors partway through a long job about an expired token | The role's session ended | Raise `role-duration-seconds` and the role's `--max-session-duration`. |
| `Permission denied (publickey)` | The SSH key in the secret isn't the one the VM was launched with | The key was rotated or the secret is corrupt (a missing final newline, a wrapped line). Fix the secret, then let the old VMs end. |
| Exit `125` with a quota message | The account's Spot vCPU quota is used up, by CI or other machines | Read the breakdown in the message (`spotexec status -A` shows it too). Lower `max_instances`, raise the quota, or wait for idle VMs to end. |
| Exit `124` | The command hit `--timeout` | Raise the task's `timeout` in `.spotexec.toml` or `--timeout` on the command line. |
| The first run in a region is slow | That region's dependency cache and container image are cold | Expected once per region. A shorter `regions` list keeps CI in warm regions. |
| Several VMs after one burst of pushes | Jobs plan launches separately | Expected ([Many pull requests, one pool](#many-pull-requests-one-pool)). The extras end after `idle_timeout`; lower `max_instances` to bound them. |

[Troubleshooting](troubleshooting.md) covers error codes in general.

## What not to do

- **Don't run `spotexec down` at the end of a job.** It ends every VM with the CI owner ID, including the ones other pull requests' jobs are running on.
- **Don't reuse your laptop's owner ID or SSH key in CI.**
- **Don't run `spotexec setup` on the GitHub runner, or to create the CI identity.** It creates IAM users and rewrites `~/.aws` profiles, none of which CI needs.
- **Don't cache the state directory between jobs.** Its queue tickets, ledger entries and locks describe processes of the job that wrote them. Restored into another job, they describe processes that don't exist.
- **Don't put `min_instances` in the CI config** expecting a warm floor: nothing in CI runs `spotexec daemon`.
- **Don't shard a suite across many matrix jobs** to make it faster. Each shard that misses a warm slot pays a cold start, and all of them plan launches separately.

## Checklist for an agent

Work through these in order. Record each value you choose, and ask the owner for the ones marked **ask**.

1. Confirm the project runs its CI checks with `sx` from a laptop, and that the tasks to run exist in `.spotexec.toml` with a `timeout` long enough for CI.
2. **Ask:** the AWS account, the regions, `max_instances`, the VM size, and which jobs move to spotexec.
3. Create the CI identity in `$HOME/.config/spotexec-ci`: `owner-id` (a lowercase UUID) and `keys/id_ed25519` (ed25519, no passphrase). Don't run `spotexec setup` for it.
4. Create (or find) the GitHub OIDC provider, then the `spotexec-ci` role with the trust policy for this repository, `--max-session-duration` covering the longest job, and the inline policy from `spotexec setup --print-policy`.
5. Write `.github/spotexec/config.toml`: `regions` (or `region`), no `profile`, `max_instances`, `idle_timeout`, `cache_bucket = "auto"`.
6. Set the secrets `SPOTEXEC_CI_OWNER_ID` and `SPOTEXEC_CI_SSH_KEY`, and the variable `SPOTEXEC_CI_ROLE_ARN`.
7. Write the workflow: `id-token: write`, `concurrency` with `cancel-in-progress`, the fork-PR split, a pinned `SPOTEXEC_VERSION` with a checksum check, the identity restore step, and `sx --sync in --timeout … --queue-timeout … <task>`.
8. Run `spotexec doctor` locally with the CI identity and config, then push and check the first run's summary line.
9. Push again within `idle_timeout`, and confirm the second run reused a warm VM: no `scale_out` event before `slot_acquired`.
10. Wait `idle_timeout` after the last run and confirm `spotexec status` (CI identity) shows no VMs.
11. Report what you set up: the role ARN, the regions, `max_instances`, the tasks that run remotely, and the two runs' timings (cold and warm).
