<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/mark-dark.svg">
    <img src="docs/brand/mark-light.svg" width="96" alt="runq">
  </picture>
</p>

<h1 align="center">runq</h1>

<p align="center"><b>Get heavy jobs off the Mac.</b><br>
A job queue for a Mac full of coding agents. It runs their builds and tests in throwaway VMs on spare computers.</p>

<p align="center"><a href="https://runq.hamardikan.com">Website</a> · <a href="docs/how-it-works.md">How it works, and what it costs</a></p>

<p align="center"><img src="site/src/og.png" width="720" alt="Real jobs over 18 hours: first all on the Mac, later mostly on two other computers"></p>

```sh
runq run --class test -- bun test    # waits its turn, or runs in a VM on another machine
runq send -- bun test                # hands the job over, so the agent and the Mac may stop
runq status                          # what runs, what waits and why
runq share off                       # stops small jobs from running side by side
```

## What it does

- **Keeps one line on the Mac.** Large jobs run alone, up to four small ones side by side. runq measures each
  command, so nobody has to say how large it is. A test that fails beside another job runs once more, alone.
  There is no daemon: the line is a folder of tickets and a file lock.
- **Sends tests away.** Tests of listed projects run on a workstation while nobody uses it. A pass there
  counts only when the output proves that everything ran.
- **Lets the agent leave.** A small server keeps sent jobs and their results, also while the Mac sleeps.
- **Leaves nothing behind.** Every job gets a new QEMU VM without a network card. What it wrote goes with it.

## Where to look

| Read this | For |
|---|---|
| [`internal/queue`](internal/queue) | The line: tickets, locks, measuring, and ending every process a job started |
| [`internal/away/seal.go`](internal/away/seal.go) | What may leave the Mac, and what never does |
| [`internal/away/server/remote.sh`](internal/away/server/remote.sh) | One job in one VM, from start to nothing left |
| [`internal/away/server/gate.go`](internal/away/server/gate.go) | The only program that one server's key can start on the other |
| [`internal/hub`](internal/hub) | Jobs and results that survive restarts and cut connections |

## Try it

The line works alone, on any Mac with Go 1.26:

```sh
go install github.com/hmrdkn-labs/runq/cmd/runq@latest
runq run --class test -- go test ./...
runq status
```

The VMs need your own machines. This copy has example names in their place:

1. Two Linux servers with KVM, reached over ssh. `scripts/server-user` makes the user `runq` there.
2. Their addresses, in `internal/away/server/server.go`, `internal/away/server/through.go` and `scripts/`.
3. Your projects, in the list `projects` in `internal/away/away.go`.
4. An image from `internal/away/image.sh`. Its id belongs in `Current` in `away.go`.

Test it with `go test ./...` on a Mac. The queue's tests start real processes and take a while.

## About this copy

I run runq at home, from a private repo. This is a copy of it without the names of my machines
and projects, so its history starts here. The status page and the service that messages an agent when its
job ends are not included. [`internal/hub/mac/tell.go`](internal/hub/mac/tell.go) is the part that writes the message.

I built runq with coding agents. It has nothing to do with the older project of the same name that runs
Docker images in QEMU.

## Licence

[MIT](LICENSE)
