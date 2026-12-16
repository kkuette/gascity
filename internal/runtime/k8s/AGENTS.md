# Native Kubernetes session provider

The native provider's default agent Pods must satisfy Restricted Pod Security:
run as non-root, disable privilege escalation, drop all capabilities, and use
the RuntimeDefault seccomp profile. Leave UID, primary GID, and `fsGroup`
unset unless the city config or operator explicitly supplies them. Gas City does
not allocate UIDs; Kubernetes admission may assign one.

The agent image uses numeric `1001:0` as its non-root fallback. Writable image
paths use group 0 with group permissions matching the owner permissions. When
`[session.k8s] run_as_group` or `GC_K8S_RUN_AS_GROUP` selects a nonzero primary
GID, preserve that GID and add supplementary GID 0 so HOME and prebaked
workspace remain writable. Preserve any configured `fsGroup`; staged `emptyDir`
workspaces need it or a cluster-assigned `fsGroup` so kubelet applies writable
volume ownership. `[session.k8s] fs_group_change_policy` or
`GC_K8S_FS_GROUP_CHANGE_POLICY` (`Always` or `OnRootMismatch`) sets the Pod's
`fsGroupChangePolicy`, and only when an `fsGroup` is set; unset writes nothing.
Do not make directories world-writable or add runtime chown to the normal
non-legacy path.

`LINUX_USERNAME` is a compatibility exception: its existing startup path needs
UID 0 for account creation, sudoers setup, ownership changes, and `su`. Keep
standalone use intact, but reject it when any UID, GID, or `fsGroup` is
explicitly configured through TOML or `GC_K8S_*` environment overrides. Do not
describe those Pods as Restricted-compatible.

## Volume mounts

`[session.k8s] volume_mounts` (or `GC_K8S_VOLUME_MOUNTS`, a JSON array that
replaces the configured list as a whole) mounts named PersistentVolumeClaims.
`config.ValidateK8sVolumeMounts` is the one rule set, run at configuration load
and again by the provider for either source; it never reads the cluster. Keep
these invariants when touching the staging or readiness path:

- A volume mounted exactly at `/workspace` holds the city (`Provider.cityVolume`).
  Such a pod is "city in place" like a `prebaked` one (`Provider.cityInPlace`):
  no `ws` or `city` `emptyDir`, no staging init container, no `stageFiles`, no
  `initCityInPod`, and the entrypoint waits on the store-ready marker. New code
  that branches on `prebaked` for those reasons branches on `cityInPlace`.
- That volume is the controller's own city, so nothing meant for one pod may be
  written onto it: no `.gc/remote-stage.toml` record, no rig binding or
  suspension projection (and so no projection marker), and the `.beads`
  endpoint mirror is verified but not rewritten (`checkBeadsInPod` with
  `mirror` false). A new in-pod write under `/workspace` needs the same guard.
  The pod spec's remote-stage environment is not on disk and stays.
- A pod that stages (no `prebaked`, no volume at `/workspace`) refuses a mount
  under `/workspace`: the staging copy and `gc init --from` would overwrite the
  volume (`validateVolumeMountsForCity`, run at provider construction and in
  `buildPod`; configuration load cannot judge it because `prebaked` comes from
  the environment). Only the agent container mounts claims; the init container
  mounts none. A mount may not overlap the controller city path where `gc`
  mounts its own `city` volume. The mount at `/workspace` may not be read-only.
- `LINUX_USERNAME` is refused on a city volume: its `chown -R` of the pod work
  directory would change the ownership of the controller's city.

## Claude configuration directory

`podClaudeConfigDir` picks the directory the pod pins as `CLAUDE_CONFIG_DIR` and
`podCredCopy` seeds it from the `claude-credentials` Secret at entrypoint time
(the only caller; `Relaunch` respawns in the warm pod and copies nothing).

- The copy walks only the visible entries of the Secret (flat keys or symlinks
  through `..data`; the `..`-prefixed volume internals never reach the
  directory), follows key links, and sets every file written from the Secret
  to `0600`. Under `LINUX_USERNAME` the entrypoint runs as root, so each file
  written from the Secret is also chowned to that user in the loop (the
  directory-wide `chown -R` stays for the pre-trust case).
- The pod-local default (`claudeConfigDir`) is ephemeral: every start rewrites
  it from the Secret.
- A directory the operator declared on a volume outlives the pod and holds the
  agent's own `CLAUDE.md`, settings and state. There `.credentials.json` always
  follows the Secret and is replaced at every start (`0600`); other missing
  files are seeded in `0600`; existing files are kept untouched in content and
  mode, and each kept file whose content differs from the Secret writes one
  line on stderr naming the file and the directory, never its content.
  Documented in `contrib/session-scripts/README.md`.
- The expected `claude-credentials` Secret carries `.credentials.json` only.
  `podCredCopy` writes one line on stderr naming every other visible file of
  the Secret, once per start on an ephemeral or declared directory alike, never
  their content: `gc: claude-credentials Secret carries extra files: <name1>,
  <name2>`. A Secret with extra files is still accepted and follows the copy
  rules above.
- The Claude launch file (`agentLaunchFileWriteFor`) exports
  `DISABLE_AUTOUPDATER=1` ahead of the exec for pods only, never in the shared
  default settings, and, unless startup dialog handling is opted out, runs
  `claudePodStatePrep` first. That filter trusts the current directory and
  fills the absent root keys of Claude's state file (`hasCompletedOnboarding =
  true`, `theme = "dark"`, `bypassPermissionsModeAccepted = true`). Precedence,
  strongest first: a value the city declares, the value the config directory
  already holds (persistent directory, or a value the agent wrote), the `gc`
  default. A declared value applies on every start, ephemeral or persistent; a
  default fills only an absent key, and nothing is rewritten when the result is
  identical to the file.
- A city declares these values through the existing operator environment
  layers (`[workspace.env]`, `[providers.*].env`, `[[agent]].env`, merged into
  `runtime.Config.OperatorEnv`), not through the Secret: `GC_CLAUDE_THEME` (a
  non-empty string), `GC_CLAUDE_HAS_COMPLETED_ONBOARDING` and
  `GC_CLAUDE_BYPASS_PERMISSIONS_MODE_ACCEPTED` (exact `"true"` or `"false"`
  after trimming; any other value is ignored as undeclared), and
  `DISABLE_AUTOUPDATER` (a non-empty value, e.g. `"0"` to re-enable the
  autoupdater). The three `GC_CLAUDE_*` names are consumed when the pod is
  built and stay out of the container environment.

  ```toml
  [workspace.env]
  GC_CLAUDE_THEME = "light"
  DISABLE_AUTOUPDATER = "0"

  [[agent]]
  name = "worker"
  [agent.env]
  GC_CLAUDE_HAS_COMPLETED_ONBOARDING = "true"
  GC_CLAUDE_BYPASS_PERMISSIONS_MODE_ACCEPTED = "true"
  ```

`ControllerConversationLocation` and `ResolveVolumeMounts` are the boundary
between `cmd/gc` and this package for a pod session's conversation. A pod's agent
runs in the pod's `/workspace` and writes its transcript under the pod's
`CLAUDE_CONFIG_DIR`, so the controller, whose own city path may differ, cannot
derive either from its own paths. `cmd/gc` resolves the mounts once
(`ResolveVolumeMounts`) and asks `ControllerConversationLocation` for the pod
work dir (the project name the transcript derives from) and the controller-side
projects root. Keep these invariants:

- `podClaudeConfigDir` and `projectedPodWorkDirForCity` stay the single source of
  truth that `buildPod` and the controller share. The controller never
  recomputes the config dir or the work dir; a change to how the pod picks
  either changes the controller's answer in the same commit.
- The projects root is empty when the controller cannot see the config dir: it
  is pod-local, or held by a volume other than the city volume
  (`writableMountHolding`, the longest writable mount, so a volume nested below
  `/workspace` is not the controller's city). The caller then treats the
  transcript as unknown, never as absent.
- The projects root is a translation, never an observation, and it cannot see a
  volume the mounts do not declare: an admission rule can mount a per-agent
  volume below `/workspace` that neither `[session.k8s] volume_mounts` nor
  `GC_K8S_VOLUME_MOUNTS` names, and the translation then names only that
  volume's mount point as the city volume shows it, whose `projects` dir may be
  missing or empty whatever the agent wrote. Nothing here can detect it, so the
  caller (`probeLaunchTranscript` in `cmd/gc`) consults a translated root only
  when its `projects` dir exists, also reads the declared config dir as the pod
  names it, and reads "not probeable", never "absent", when no consulted root
  exists. Do not tighten the translation to guess at undeclared volumes.
- The root is a Claude-family root: the keyed probe of another family never
  searches it (`workertranscript.KeyedProbeHonorsRoots`), so the caller applies
  it to a Claude-family provider only.

## Session pod owner reference

`GC_K8S_OWNER_REFERENCE` (a JSON object with `apiVersion`, `kind`, `name`,
`uid`, and optional `controller` and `blockOwnerDeletion`) is parsed once by
`parseOwnerReferenceEnv` when the provider is built and set by `buildPod` as
`metadata.ownerReferences` on every session Pod. Kubernetes garbage collection
then removes the Pods when the owner goes away, with no cleanup code in Gas City.

- **The owner is a stable object, never the controller Pod.** Session Pods must
  survive a controller restart.
- **A wrong owner deletes the session Pods.** Gas City does not check the owner
  against the cluster, and the API server only validates the shape of the
  reference (non-empty `apiVersion`, `kind`, `name`, `uid`); it accepts a
  reference to an owner that does not exist. The garbage collector judges
  afterwards: an owner that is missing, has a different `uid` (mistyped, or a
  city recreated under the same name), or is namespaced in another namespace than
  the Pods counts as absent, and the Pods are deleted once all their owners are
  absent. Sessions then vanish without a Gas City error and the controller
  recreates them. The owner must be in the Pods' namespace or cluster-scoped.
- **A bad value fails provider construction.** Unknown fields, trailing data and
  an empty required field are errors that name the variable. There is no
  `city.toml` form: a `uid` is not something an operator writes by hand.
- **Pods are still found by labels, not by owner.** Adoption, `ListRunning` and
  the informer ignore `ownerReferences`. A Pod created without a reference stays
  managed and is not patched to gain one on adoption.
- **Garbage collection does not cover finished Pods.** A `Succeeded` or `Failed`
  Pod whose owner still exists is not collected by this mechanism.

## Credentials in the pod definition

A variable named in `[session.k8s] secret_env` reaches the container only as
its `valueFrom.secretKeyRef` entry, never also as a literal `value`:
`buildPodEnvWithSecretEnv` adds those names to `skip` before it copies the
forwarded environment. Pod definitions are readable by anyone who can `get`
pods, so keep credential values out of every serialized field of the pod, and
test for the value in the whole marshaled pod, not only in `env`.

## Supervisor API address

`[session.k8s] api_url` (or `GC_K8S_API_URL`, which wins when non-blank) is the
base address of the city supervisor's HTTP API as session Pods reach it, one per
city. `resolveSupervisorAPIURL` is its one resolver: the environment alone in
`NewProviderWithConfig`, then again in `NewSeamBackedWithConfig` once
`WithSupervisorAPIURL` has carried the configured value (options cannot fail,
so the refusal waits for them). `config.ValidateK8sAPIURL` is the one rule set,
run at configuration load and by the provider for either source. Keep these
invariants:

- **The variable is `GC_REMOTE_STAGE_API_URL`**, set by `remoteStageEnv` beside
  `GC_REMOTE_STAGE_CONTROLLER` and `GC_REMOTE_STAGE_CITY` and only with them (a
  pod without a controller city carries no address), re-exported by
  `suRemoteStageExports` for `LINUX_USERNAME` pods and kept by the cleared-env
  `gc init` of `initCityInPod`. With no address, no name appears anywhere in the
  pod or the init command. Keep the name in step with `cmd/gc`.
- **A literal value, never a `secretKeyRef`.** An address is not a secret, and
  the form `http(s)://<host>[:<port>]` refuses credentials, a path, a query and
  a fragment precisely because a pod definition is readable by anyone who can
  `get` pods. An error message names the setting and the rule, never the value.
- **Created pods keep their environment.** A pod started before the key was set
  has no address until it is recreated; nothing patches a running pod.

## Pod informer (controller only)

Five session-pod reads are served from one shared, namespaced pod informer
(`informer.go`) instead of a LIST per operation: `servingPod` (behind
`IsRunning`, `IsAttached`, `GetLastActivity`, `ProcessAlive`, `Peek` and
`ObserveLivenessWithError`), `getPodIdentityMeta`, `findRunningPodObject` and
`findPod`.
`Start`, `Stop` and `ListRunning` stay direct; they act on, or attest to the
completeness of, the API server's answer, so a cache must never stand in for it.
Keep it that way when adding a call site: a read that gates a destructive action
or a completeness claim lists directly.

- **Opt-in is process-level and controller-only.** `EnablePodInformer(ctx)` is
  called by the two controller entry points in `cmd/gc` (`doStartStandalone` in
  controller mode, `startOneCity`) through `enableK8sPodInformer`. There is no
  env var, config key or interface for it. A provider built while no opt-in is
  live (CLI helpers, one-shot start, pollers) has no informer and reads
  directly. Several opt-ins, one per supervised city, share one registry that
  stops when the last context ends.
- **One LIST and WATCH per (kubeconfig context, namespace) per process.** The
  informer selects pods by the label `gc-session` (existence), resync is 0, and
  it opts out of streamed WatchList so the API sees one LIST then one WATCH.
  Managed fields are stripped on the way in. `podInformer.pod(name)` returns a
  copy with name, UID, phase, deletion timestamp, init and app container
  waiting reason and message, conditions, labels and annotations.
- **Only three selectors are served from cache:** `gc-session=<label>`,
  `app=gc-agent`, and the field `status.phase=Running`. Any other selector or
  field is a counted direct read. Cached lists are sorted by name.
- **A cache-served negative is confirmed.** When the cached answer is not
  positive for the caller (no pod, or no running pod for the sites that need
  one), one direct list decides before the caller acts. A failed confirming
  list is an error, never absence (wrapped in `ErrRuntimeUnavailable` at the
  two observation sites). For liveness, a cached running pod whose `agent`
  container status is known not running is also a negative, because
  `probeTmuxLiveness` treats it as definitive without exec, so it is confirmed
  directly.
- **An unusable informer falls back, counted.** Not synced, initial sync failed
  or stopped each read directly, increment `fallbackCounts()[reason]`, and log
  the reason once to the provider's stderr writer.
- The `gc-session` label is set unconditionally in `buildPod` and has been since
  `pod.go` was created (`0bea5715ed3`); the informer's label scope relies on it.

## Session probe

One exec answers every question about a session (`probe.go`). Keep these
invariants when touching it:

- **The pod's status answers a negative before any exec.** `servingPod` returns
  `podAbsent`, `podNotServing` (no Running pod that is not being deleted) and
  `containerStopped` (agent container known not running): the five questions
  (`IsRunning`, `IsAttached`, `GetLastActivity`, `ProcessAlive`, `Peek`) answer
  their negative with no exec, and `ObserveLivenessWithError` answers
  `Liveness{}` with a nil error. `podServing` and `podUnknownContainer` (status
  not filled in yet, which proves nothing) leave the question to the probe.
  A pod being deleted is not running for `IsRunning`.
- **One `sh -s` per question, never more.** The script and the process names go
  on standard input (names quoted by `internal/shellquote`), so no process
  command line contains a name `pgrep` looks for, and the shell's PID (`$$`) is
  left out of its answer. Every command's exit code is written after its output
  and the script always exits 0.
- **Unknown is never absence.** An exec that did not run, a shell that exited
  non-zero (126/127), output with a missing or malformed section or without the
  `end` marker is unknown: the boolean questions answer false or zero, and
  `ObserveLivenessWithError` answers `ErrRuntimeUnavailable` after
  `livenessProbeAttempts` tries (a shell that exited non-zero is asked once).
  A cut inside the process section after tmux answered keeps `Running`.
- **Values.** `IsAttached` compares the attach output to `"1"` exactly (two
  clients read as not attached). `ProcessAlive` with names is "tmux alive and
  one name found": a live process under a dead tmux is not a live session.
  `GetLastActivity` discounts gc's own keystrokes (`pokes.Discount`); `poke`
  itself reads the raw activity directly, before and after the send.
- `probeTmuxLiveness` stays for `Start`'s stale-pod check.
- **A short memory of "yes", shared by every reader** (`probe_memory.go`). The
  controller and the API hold the same `*Provider`, so one probe serves both
  for `probeMemoryTTL` (5 s, counted from the start of the exec). Keep it to:
  - **Only a complete probe in which tmux was alive is kept** (`has`, `win` and
    `att` all 0). A "no", an error, a cut output and a process name that was not
    found are never published and never clear a valid snapshot; they are asked
    again on every question. A found process name is kept with its own age.
  - **Key: session + pod UID + agent container ID.** A replaced pod or a
    restarted container is not served the old answer, with no exec to find out.
    A pod whose status has no UID or container ID (`podUnknownContainer`) has no
    key: nothing is read from or written to the memory for it. The pod's status
    is read before the memory, so a status "no" outranks a remembered "yes".
  - **Invalidation opens a new generation.** `Start`, `Relaunch`, `Stop`,
    `Interrupt`, `Nudge`, `SendKeys` and `ClearScrollback` invalidate (`Stop`
    deletes the entry). A probe publishes only into the generation it started
    in, and a caller never joins a probe of an earlier generation. `poke` still
    reads the raw activity directly.
  - **Callers that act on the answer read fresh** (`askSession(…, fresh)`,
    `isRunningFresh`): they skip the memory and never join a probe that left
    before them. The driving-verb gates of `seamBackedProvider` are fresh. A new
    reader that stops, restarts, drains or quarantines on an answer reads fresh;
    a remembered "yes" only delays the discovery of a death by up to
    `probeMemoryTTL`.
  - **How a caller asks for fresh.** `*Provider` and `seamBackedProvider`
    implement `runtime.FreshReader`; the caller wraps the one decisional read in
    `runtime.FreshReadsFor(sp, name)` and calls the same method on the view
    (`IsRunning`, `IsAttached`, `IsAttachedWithError`, `GetLastActivity`,
    `ProcessAlive`, `ObserveLivenessWithError`; `freshView`). The view is the
    provider for every other method and capability, so it is never kept or
    passed on as the provider. `FreshReadsFor` returns `sp` unchanged for a
    provider without the capability, an unknown route, or a router that falls
    through to another backend (auto). Under `auto`, therefore, the decision
    sites read the short memory (at most `probeMemoryTTL`, 5 s) for activity,
    attachment and idle; liveness observed for an effect stays fresh, because
    `auto.ObserveLivenessSince` calls `runtime.ObserveLivenessSince` per backend,
    which reads through `FreshReadsFor`. No city runs `auto` today, and an
    activity at most 5 s old is within the rule. `IsAttachedWithError` is
    implemented here and is always read from the pod: its callers hold a
    destructive action on it and need no wrapper. It answers `(value, nil)`, as the fallback to
    `IsAttached` did, **including when the probe could not answer**: it never
    returns `ErrRuntimeUnavailable`, which the capability contract
    (`internal/runtime/runtime.go`) asks of "could not tell". So k8s must not
    declare `CanReportAttachment` until it does, or a failed probe will open a
    fence. Never route `runtime.FreshActivityProvider` through the view.
  - **`runtime.ObserveLivenessSince` reads fresh on k8s without k8s
    implementing `FreshLivenessObserver`.** Its fallback reads
    `ObserveLivenessWithError(FreshReadsFor(sp, name), …)`, so the v2 "fresh
    for the effect" readers (nudge delivery, fences, chat, healing, reap) never
    get the memory. Do not add `ObserveLivenessSince` to k8s: it would make
    `runtime.FreshReadable` true for k8s and change the fence tiers.
  - **Concurrent callers share one exec**, hand-made (no `singleflight`). The
    probe runs detached from its callers, bounded by
    `livenessObservationTimeout`; each caller waits under its own context and
    gets "unknown" when it expires, which does not cancel the probe.
  - **Never keep a route's answer.** The memory is per session; a list built
    from it has no slow shared mode.
- **Execs are counted, per question and per class of caller** (`probe_count.go`).
  Every exec on a probe path goes through `Provider.execInSession`, the one
  place that counts; the count is under `class.question` (`api.liveness`,
  `default.peek`, ...), with the questions `liveness`, `activity`,
  `attachment`, `process`, `peek`, `meta` and `other` (the driving verbs and
  untagged execs). A probe is counted once, under the question of the caller
  that started it, never for the callers that joined it or were served from the
  memory. Keep these invariants:
  - **The tag travels in the context** (`execContext`), so the probe a caller
    starts is counted for it although it runs detached. A new probe-path exec
    calls `execInSession`, not `ops.execInPod`; start-up, staging and relaunch
    are not questions about a session and stay uncounted.
  - **The class is the provider view's.** `seamBackedProvider.CallerView(class)`
    is a copy of the same concrete type (every capability assertion still
    holds) over the same `raw`, so the memory and the counters are shared; the
    `FreshReads` view keeps its class. A new method on the seam-backed provider
    passes `s.class` to the raw `...For(class, ...)` form, never the plain
    method, or its execs fall under `default`.
  - **Exposure is one field, no log line.** `runtime.ExecCountReporter` gives
    cumulative totals; `cmd/gc` adds them to the end-of-pass trace record as
    `runtime_exec_counts` (always, armed trace or not). Read a window as the
    difference of two passes. A composite is read at its leaves; hybrid is
    copied leaf by leaf (`hybrid.Provider.CallerView`), so the count per class is
    right behind it; auto is not copied, so its calls are counted as `default`. A
    router used in a city must implement `runtime.CallerClassViewer` or accept
    the `default` count.
- **A page's probes are warmed in parallel, bounded** (`probeWarmConcurrency` 8,
  `probeWarmTimeout` 4 s, `probe_memory.go`). `runtime.WarmSessionProbes(sp,
  names)` groups names by leaf (`ResolveBackend`) and hands each group to a leaf
  that implements `runtime.ProbeWarmer`; the others are not asked, so another
  provider pays no probe more (REQ-012). The k8s warm-up asks the one probe a
  row's `IsRunning` asks, through the memory like any non-deciding reader (not
  fresh), only for a session whose pod status says `podServing` with a valid
  key, and publishes into the memory only. Keep these invariants:
  - **Where it is called.** Both session list handlers call it once per request,
    before the runtime overlay (`Manager.EnrichInfos`), which reads every listed
    active session before the page is cut; the rows read it again after. A
    warm-up placed after the overlay warms nothing. No route is kept: each
    request warms what it is about to read.
  - **What it bounds, and what it does not.** The warm-up phase ends within
    ceil(N / 8) x 4 s even when every exec blocks. A probe still running when its
    wait ends is left to finish (10 s, `livenessObservationTimeout`) and
    publishes if it answers. An error and a dead tmux are never kept, so the
    session is probed again by the reader of its row: the worst case of a page
    with several blocked execs is not shown to be shorter than without the
    warm-up. Do not write a worst case for the page from the warm-up's bound.
  - A decision still reads fresh: the warm-up never serves or weakens it.
- `fakeK8sOps` plays the script: it answers `sh -s` by asking its configured
  answers for each `tmux` and `pgrep` command, so a test that configures
  `tmux has-session` still works. A test that configures the answer of
  `sh -s` itself gets exactly that.
