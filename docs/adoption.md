# Getting people to try tare

Status on 2026-12-09: 93 repo views and 15 unique visitors in the last 14
days, mostly from github.com. One release (v0.1.0, 2026-10-27), not in krew,
no Homebrew tap, Discussions turned off. The tool is ahead of its
distribution: the work is making tare easy to find and fast to try.

## Positioning

Rightsizing is a proven need, and a crowded one. The free tier is KRR
(closest: CLI, Prometheus, no agent), Goldilocks and VPA in recommend mode.
The paid tier is continuous automated rightsizing (ScaleOps, CAST AI,
PerfectScale, StormForge, Densify). "Another rightsizing CLI" will not stand
out. These will:

1. **Trust.** "Will it OOMKill prod?" is the first objection to any
   rightsizer. Runtime ceilings, PSI pressure, CPU limits held and
   `UNVERIFIED` instead of guesses all answer it. KNOWN-FAILURES.md is the
   evidence.
2. **On-prem, bare metal and air-gapped clusters.** Cost tools speak in cloud
   dollars. The question there is "how many more workloads fit before the
   next hardware purchase", and PSI is reliably available.
3. **On-prem GPUs.** "GPUs idle: 3 of 16" from an honest measurement is an
   easy line for a budget owner to act on.

Weak spot: managed clouds, where PSI is uneven (not exposed on AKS, off by
default on Amazon Linux 2023 and RHEL kernels).

## 1. Make trying it take 10 seconds (first)

- [ ] **krew**: a manifest plus a PR to `kubernetes-sigs/krew-index`, so
      users can run `kubectl krew install tare`. krew's index is also a way
      people discover plugins.
- [ ] **Homebrew tap**: `brew install 2listic/tap/tare`.
- [ ] **README opens with `--demo`**, so people can try tare without a
      cluster or Prometheus:
      `kubectl krew install tare && kubectl tare report --demo`
- [ ] **Sample HTML report online** (`-o html --demo`), so people can see
      the output before installing.
- [ ] **Cut v0.2.0** so the project looks active.

## 2. Content: tell the story, not the tool

People share surprising findings, not tool announcements. Write each one as
a post that ends with the `--demo` command.

- [ ] **"Rightsizing CPU limits made our p95 18x worse"**: the Online
      Boutique experiment. This is the headline.
- [ ] **"Your rightsizer will OOMKill your JVM"**: the case for runtime
      ceilings.
- [ ] **"The metric your rightsizer ignores: PSI"**: usage graphs hide
      starved containers.
- [ ] **Fair comparison of tare, KRR, Goldilocks and VPA** on the same
      workloads, including where tare loses.

## 3. Where to post (one post per piece of content, spread out)

- [ ] Show HN, with the 18x story as the hook
- [ ] Reddit: r/kubernetes, r/devops, r/sre
- [ ] Kubernetes Slack (#sig-autoscaling, #kubectl-plugins), CNCF Slack
- [ ] Newsletters: KubeWeekly, Learnk8s, DevOps'ish
- [ ] Curated lists: awesome-kubernetes, awesome-kubectl-plugins
- [ ] Talks at Kubernetes Community Days, local meetups and FOSDEM (check
      the room deadlines now). Talk idea: "Why usage-based rightsizing
      breaks production".
- [ ] X and LinkedIn threads built on the same findings

## 4. Find design partners (the most valuable step)

- [ ] Contact 5–10 on-prem, bare-metal or GPU platform teams with this
      offer: "I'll run tare on your cluster with you for 30 minutes, for
      free." `--redact` makes it safe for them to share the output.
- [ ] From each session collect bugs, a quote you can use, and whether
      they would pay (for a CI gate, multi-cluster history, or support).

## 5. Make it easy to come back and give feedback

- [ ] Turn on GitHub Discussions.
- [ ] Add an issue template titled "share your (redacted) report".
- [ ] Track release downloads, krew installs and GitHub traffic. No
      telemetry: being read-only with no phone-home is part of the pitch.

What went out and what it did is logged in [social.md](social.md).

## Order

| When | What |
|---|---|
| Week 1 | krew, Homebrew, README with `--demo` first, sample report online, v0.2.0 |
| Week 2 | The "18x worse" post, then Show HN and Reddit |
| Weeks 3–4 | The comparison post, newsletter submissions, first design-partner calls |
| Ongoing | One post from your findings every 2–3 weeks, talk submissions |

## Later: the feature that makes tare a recurring tool

The CI gate from `docs/use-cases.md`: a non-zero exit code when a proposed
change is unsafe, then reading the proposed values from the manifest diff.
It turns a run-once report into a check on every pull request, and it is
the clearest candidate for a paid tier.
