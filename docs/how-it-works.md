# How jobs leave the Mac, and what it costs

Agents run many builds and tests. All of them together are too much for one Mac, so `runq` moves what
it can to two machines I already own. This page explains the whole path and its price.

## The parts

```mermaid
flowchart LR
  subgraph mac["the Mac"]
    agent["agent"] --> runq["runq"]
    runq --> line["line for heavy jobs"]
    page["status page, tells the agent"]
  end
  subgraph lab["homelab"]
    hub["runq-hub: keeps jobs and results"] --> vm1["VMs, none for now"]
  end
  subgraph pc["workstation"]
    gate["runq-gate: store, start, delete"] --> vm2["VMs, 6 at once"]
  end
  runq -- "runq send" --> hub
  hub -- "narrow key, home network" --> gate
  runq -- "runq run, over Tailscale" --> vm1
  runq -- "runq run, over Tailscale" --> vm2
  hub -. "result" .-> page
```

| Part | Runs on | Code |
|---|---|---|
| `runq`: the command, and the line for heavy jobs | The Mac | `cmd/runq`, `internal/queue` |
| Packing a checkout, and the list of repos that may leave | The Mac | `internal/away` |
| `runq-hub`: takes jobs, picks the server, keeps results | homelab | `cmd/runq-hub`, `internal/hub` |
| `runq-gate`: all that homelab's key can start | workstation | `cmd/runq-gate`, `internal/away/server/gate.go` |
| The job script: starts a VM and removes it | both servers | `internal/away/server/remote.sh` |
| Sending, fetching, and the line to an agent's thread when its job ends | the Mac | `internal/hub/mac` |

## Who decides

**homelab is the control plane for sent jobs only.** There are two paths:

| | `runq send` | `runq run` |
|---|---|---|
| Who decides | The hub on homelab | `runq` on the Mac |
| Where it runs | Workstation first, then homelab | Tests of listed projects: the workstation, else the Mac. With `--image`: either server. All else: the Mac, in line |
| The agent | May stop; its thread gets a line at the end | Waits for the result |
| The Mac asleep | The job goes on; the line comes later | The job ends |
| homelab down | Does not work | Works, except on homelab |
| workstation off or in use | Runs on homelab, 3 to 5 times slower | Tests run on the Mac |

## The life of a job

1. **Pack.** `runq` makes one archive of the files git tracks or would add. Git history, ignored files and
   `.env` stay here. A file named like a secret or a database stops the job. Repos with private files send
   only committed work. Only listed projects may leave.
2. **Find a place.** Six jobs at once on the workstation. None on homelab since 2026-12-24, because its fan is
   loud; the file `slots` on each server says how many. A server needs 10 GB of free
   disk, and 4 GB of free memory beyond what the job asks for.
3. **Install packages,** outside the VM and without running their scripts. The result is a disk that later
   jobs with the same lock file use again. For the hub's jobs homelab does this and sends the disk, so the
   workstation opens nothing it is sent.
4. **Start a VM** with QEMU and KVM: 4 processors, 4 GB of memory (6 GB for browser jobs), no network card.
   It reads the image, the packages and the archive, and can change none of them.
5. **Run.** Every second the script checks whether someone uses the PC, whether the disk is nearly full and
   whether the job wrote over 500 MB. Each of these ends it.
6. **Return** the output, the exit code and the folders asked for with `--bring`.
7. **Remove everything.** What the VM wrote was in a file without a name, which the system deletes with the
   VM, also after a crash. The next job starts from the same image.

## The line on the Mac

Jobs that stay here wait in one line. A large job runs alone. Since 2026-12-26 up to four small ones run
side by side, by what they really use and not by their class:

- **Small** means under 2.5 GB and 2.5 cores, with everything the job starts.
- **Others may join** once a job has stayed small for 30 seconds, or at once when its last three runs were
  small. At least 40% of memory must be free on the Mac, and the load below its number of cores.
- **Alone:** commands that were large lately, picture checks (`ui.mjs`), and jobs that read their input
  from a pipe. A build starts alone, and others may join if it stays small.
- **Never together:** two jobs of one checkout, or the same command in two checkouts. Both may use one
  fixed port, and the second would test the first one's server.
- **Order:** the first in line starts first. A command that always took under 30 seconds may pass, but each
  waiting job is passed three times at most.

A test or browser job that fails beside others runs once more, alone, so its command must be safe to
repeat. If it passes then, the output says "passed at the second try". The failure stands when a random
test found a case that breaks it, or when `runq` could not read what the first run printed. Builds and
installs never run again by themselves.

Each record names the neighbours of its job. `runq share off` brings back the rules of before, for the next
job that starts. `runq` does it by itself when macOS reports that memory is short.

## What it costs

Measured on 2026-12-24 at 06:45, over the 18.2 hours before. Jobs sent with `runq send` are not in these
numbers; the hub counts those itself.

### Money

No cloud and no subscription: both servers were here already. **Power is not measured.** From the
processors' rated power (65 W and 35 W) and their busy hours, they used about 0.8 kWh in that time. The
rest of each machine comes on top.

### Where the time went

| | Jobs that started | Hours of jobs | Hours with at least one job |
|---|---|---|---|
| The Mac | 497 | 14.7 | 14.5 |
| workstation | 450 | 25.0 | 8.4 |
| homelab | 99 | 14.9 | 6.9 |

73% of the job hours were off the Mac. That is **not** 73% saved, because the same job takes longer there.

### Speed

| | The Mac | workstation | homelab |
|---|---|---|---|
| One test suite, the run alone (12-23) | 18.5 s | 32 s | 92 s |
| An empty job from a tiny repo: packing, VM, return | none | 8.2 s | not measured |

So a short job is faster on the Mac when nobody waits there. Leaving pays off when there is a line: on
12-23 between 12:00 and 15:00 half of the jobs on the Mac waited 18 to 32 minutes or more.

### Work done twice

Tests that go to the workstation by themselves count only when they pass. Until 2026-12-24 every other
end ran the whole command again here:

| Why it came back | Times | Then here |
|---|---|---|
| Failed there | 47 | 21 failed too, 5 passed, 21 were cancelled or gave up waiting |
| Never got a place, or was not allowed to leave | 40 | 23 passed, 11 failed, 6 cancelled |

**The 5 that passed here were looked at one by one.** Four are from before 21:47 on 12-23, when the VM had
no Node and slow tests had only 5 seconds. The fifth was a test with random input whose files were being
changed at the time; its final version passed there 15 times out of 15. Since 21:47, that is 1 of the 17
repeats that ran to their end.

So repeating a whole suite was nearly all waste. Now:

- After a failure there, the test files that failed run here first. If they fail again, that is the
  result. Only if they pass, the whole suite runs, and the output names what passed at the second try.
- A random test (fast-check) that found a case which breaks it stays failed, with its seed and path. A
  second run would try other cases. Until the evening of 12-24 such a failure could end as a pass.
- Its output is kept and its path printed at once, so an agent can start on the fix.
- A job stops waiting for the workstation as soon as the Mac is free. Before, 18 jobs waited 58 minutes
  for nothing, 9 of them while the Mac was free.
- The reason why a job came back is in its record.

### Memory and disk

| | workstation | homelab |
|---|---|---|
| Memory of all VMs, at 4 GB each | 24 of 31 GB | none for now |
| Disk in use | 9.2 GB | 7.3 GB |
| of that, VM images (824 MB each, two are old) | 2.4 GB | 2.4 GB |

Packages stop at 6 GB for each kind and go after 7 unused days. The hub keeps results for 14 days, and at
most 5 GB. One job's archive is 27 to 29 MB in two web apps.

### What we took on

- **Code to maintain:** about 3,300 lines for packing, servers and hub and 2,400 for the queue, and 2,900
  lines of tests.
- **Trust:** source code of four repos is on two more machines while a job runs. homelab has one key to the
  workstation, which can only start `runq-gate`. `scripts/check-gate` shows what it cannot do.
- **Linux instead of macOS:** a test that needs the Mac fails there. Nothing that needs a network works.
- **The PC comes first:** when someone sits down at it, its jobs stop and their work is lost.

### Measure again

```sh
cat ~/.cache/check/heavy.lock.queue/all-*.jsonl |
  jq -s 'unique_by([.pid, .queued_at, .finished_at, .on]) | map(select(.started_at)) | group_by(.on // "")[]
    | {on: (.[0].on // "the Mac"), jobs: length, hours: (map(.finished_at - .started_at) | add / 360 | round / 10)}' -c
```

## When something is wrong

| Do this | How |
|---|---|
| See what runs and waits | `runq status`, `runq jobs` |
| Stop small jobs from running side by side | `runq share off`, and `runq share on` |
| Keep one job on the Mac | `RUNQ_HERE=1` before the command |
| Change how many jobs a server takes | `echo 6 >~/.cache/runq-away/slots` there, as user `runq`. With 0 the running ones end first |
| Switch a server off, and stop its jobs | `touch ~/.cache/runq-away/stop` there, as user `runq` |
| Take homelab's key away | `ssh runq@workstation.example.ts.net 'rm -f ~/.ssh/authorized_keys'` |
| Release a change | `go install ./cmd/runq` (Mac), `scripts/release-hub`, `scripts/release-gate` |
