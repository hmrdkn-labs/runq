// Builds dist/: the pages below in one frame, the chart of a real day from data/day.json, and assets
// whose names carry their hash. It reads only files of this folder.
import { cpSync, mkdirSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";

const root = join(import.meta.dir, "..");
const src = join(root, "src");
const dist = join(root, "dist");
const read = (path: string) => readFileSync(path, "utf8");
const site = "https://runq.hamardikan.com";
const mark = `<svg viewBox="0 0 64 64" aria-hidden="true"><rect class="mark-ink" x="12" y="10" width="32" height="32" rx="8" fill="none" stroke-width="8"/><path class="mark-ink" d="M44 34v16a6 6 0 0 0 6 6h9" fill="none" stroke-width="8"/><rect class="mark-job" x="22" y="20" width="12" height="12" rx="2"/></svg>`;

// The day ------------------------------------------------------------------------------------------

type Row = [machine: number, kind: number, queued: number, started: number, ended: number, outcome: number, cameBack: number];
const day: { gap: [number, number]; jobs: Row[] } = JSON.parse(read(join(root, "data/day.json")));
const machines = ["the Mac", "the workstation", "the small server"];
const kinds = ["Tests", "Build or script", "Browser tests", "Install"];
const outcomes = ["passed", "failed", "stopped or not done there"];
const hour = 3600;

const clock = (at: number) => {
  const minutes = Math.floor(at / 60) + 12 * 60;
  return `${String(Math.floor(minutes / 60) % 24).padStart(2, "0")}:${String(minutes % 60).padStart(2, "0")}`;
};
const long = (seconds: number) => {
  if (seconds < 60) return `${seconds} s`;
  const minutes = Math.round(seconds / 60);
  return minutes < 60 ? `${minutes} min` : `${Math.floor(minutes / 60)} h ${minutes % 60} min`;
};

function chart() {
  const width = 1600;
  const span = 19 * hour;
  const x = (at: number) => Math.round((at / span) * width * 10) / 10;
  const out: string[] = [];
  const lane = 15;
  let y = 44;

  // How many wait for the Mac, as steps.
  const steps = new Map<number, number>();
  const add = (at: number, n: number) => steps.set(at, (steps.get(at) ?? 0) + n);
  for (const [machine, , queued, started, ended] of day.jobs) {
    if (machine !== 0) continue;
    add(queued, 1);
    add(started < 0 ? ended : started, -1);
  }
  const tall = 7;
  const most = 17;
  const base = y + most * tall;
  let n = 0;
  let line = `M0 ${base}`;
  for (const [at, change] of [...steps].sort((a, b) => a[0] - b[0])) {
    line += `H${x(at)}V${base - (n + change) * tall}`;
    n += change;
  }
  const waiting = `<path class="wait" d="${line}H${x(18.8 * hour)}V${base}Z"/>`;
  out.push(waiting, `<text class="name" x="64" y="24">Waiting for the Mac</text>`);
  y = base + 38;

  const bars: string[] = [];
  machines.forEach((name, machine) => {
    out.push(`<text class="name" x="64" y="${y}">On ${name}</text>`);
    y += 12;
    const ends: number[] = [];
    const shown = day.jobs
      .filter((job) => job[0] === machine && job[3] >= 0 && (job[5] < 2 || (!job[6] && job[4] - job[3] >= 20)))
      .sort((a, b) => a[3] - b[3]);
    for (const [, kind, queued, started, ended, outcome] of shown) {
      let row = ends.findIndex((end) => end <= started);
      if (row < 0) row = ends.length;
      ends[row] = ended;
      const waited = started - queued;
      const words = `${kinds[kind]} on ${name}, started ${clock(started)}, ran ${long(ended - started)}${waited > 2 ? ` after waiting ${long(waited)}` : ""}: ${outcomes[outcome]}.`;
      bars.push(`<rect class="m${machine} o${outcome}" x="${x(started)}" y="${y + row * lane}" width="${Math.max(1.6, x(ended) - x(started))}" height="${lane - 3}" data-job="${words}"/>`);
    }
    y += ends.length * lane + 38;
  });

  const bottom = y - 14;
  const grid: string[] = [];
  for (let h = 0; h <= 18; h += 2) {
    grid.push(`<path class="grid" d="M${x(h * hour)} 0V${bottom}"/><text x="${x(h * hour) + 6}" y="${bottom + 4}">${clock(h * hour)}</text>`);
  }
  const [from, to] = day.gap;
  const gap = `<rect class="gap" x="${x(from)}" y="0" width="${x(to) - x(from)}" height="${bottom - 16}"/><text x="${x(from) + 6}" y="18">no record</text>`;
  return `<svg viewBox="0 0 ${width} ${bottom + 12}" role="img" aria-label="Jobs on three machines from 12:29 to 06:42. Until 21:00 almost all run on the Mac, one after another, with up to ${most} waiting. After that most run on the two other machines, several at once.">${grid.join("")}${gap}${out.join("")}<g class="bars">${bars.join("")}</g></svg>`;
}

function hours() {
  const middle = (all: number[]) => all.sort((a, b) => a - b)[Math.floor(all.length / 2)];
  const rows: string[] = [];
  for (let h = 0; h < 19; h += 1) {
    const [lo, hi] = [h * hour, (h + 1) * hour];
    const came = day.jobs.filter((job) => job[2] >= lo && job[2] < hi);
    const waits = came.filter((job) => job[0] === 0 && job[3] >= 0).map((job) => job[3] - job[2]);
    const ran = machines.map((_, machine) =>
      day.jobs.reduce((sum, job) => (job[0] === machine && job[3] >= 0 ? sum + Math.max(0, Math.min(job[4], hi) - Math.max(job[3], lo)) : sum), 0),
    );
    rows.push(`<tr><th scope="row">${clock(lo)}</th><td>${came.filter((job) => !job[6]).length}</td><td>${waits.length ? long(middle(waits)) : "none started"}</td>${ran.map((s) => `<td>${(s / hour).toFixed(1)}</td>`).join("")}</tr>`);
  }
  return `<div class="table"><table><thead><tr><th scope="col">Hour from</th><th scope="col">Jobs that came in</th><th scope="col">Typical wait on the Mac</th><th scope="col">Job hours: Mac</th><th scope="col">Workstation</th><th scope="col">Small server</th></tr></thead><tbody>${rows.join("")}</tbody></table></div>`;
}

// The map of the machines, on How it works.
const map = `<div class="map" tabindex="0" role="group" aria-label="Map of the machines"><svg viewBox="0 0 1100 470" role="img" aria-label="The Mac holds the agents and the line. runq run goes from the Mac straight to the workstation. runq send goes to the hub on the small server, which gives the job to the workstation.">
<rect class="box" x="0" y="0" width="390" height="470" rx="6"/><text class="name" x="48" y="58">The Mac</text><text class="soft" x="48" y="88">coding agents, and runq</text><text x="48" y="216">The line: one large job at a time</text><rect class="job here" x="48" y="236" width="34" height="34" rx="6"/><rect class="job here" x="92" y="236" width="34" height="34" rx="6"/><rect class="job here" x="136" y="236" width="34" height="34" rx="6"/><rect class="job here" x="180" y="236" width="34" height="34" rx="6"/><rect class="job here" x="224" y="236" width="34" height="34" rx="6"/><rect class="job here" x="268" y="236" width="34" height="34" rx="6"/>
<rect class="box" x="712" y="0" width="388" height="180" rx="6"/><text class="name" x="760" y="52">The workstation</text><text class="soft" x="760" y="82">six VMs, when nobody uses it</text><rect class="job" x="760" y="104" width="34" height="34" rx="6"/><rect class="job" x="808" y="104" width="34" height="34" rx="6"/><rect class="job" x="856" y="104" width="34" height="34" rx="6"/><rect class="job" x="904" y="104" width="34" height="34" rx="6"/><rect class="job" x="952" y="104" width="34" height="34" rx="6"/><rect class="free" x="1000" y="104" width="34" height="34" rx="6"/>
<rect class="box" x="712" y="280" width="388" height="190" rx="6"/><text class="name" x="760" y="332">The small server</text><text class="soft" x="760" y="362">the hub, and no VMs for now</text>
<path class="run" d="M390 90H694"/><path class="tip-run" d="M712 90l-20-9v18z"/><text x="414" y="76">runq run: the agent waits</text>
<path class="send" d="M390 400H694"/><path class="tip-send" d="M712 400l-20-9v18z"/><text x="414" y="386">runq send: the agent leaves</text>
<path class="send" d="M906 280V198"/><path class="tip-send" d="M906 180l-9 20h18z"/><text x="926" y="238">one narrow key</text>
</svg></div>`;

// The pages ----------------------------------------------------------------------------------------

type Page = { path: string; name: string; title: string; about: string; body: string; next: string[] };
const table = (head: string[], rows: string[][]) =>
  `<div class="table"><table><thead><tr>${head.map((h) => `<th scope="col">${h}</th>`).join("")}</tr></thead><tbody>${rows.map(([first, ...rest]) => `<tr><th scope="row">${first}</th>${rest.map((c) => `<td>${c}</td>`).join("")}</tr>`).join("")}</tbody></table></div>`;
const steps = (all: [string, string][]) => `<ol class="steps">${all.map(([h, p]) => `<li><h3>${h}</h3><p>${p}</p></li>`).join("")}</ol>`;
const top = (title: string, lead: string) => `<div class="hero"><h1>${title}</h1><p class="lead">${lead}</p></div>`;

const pages: Page[] = [
  {
    path: "",
    name: "Overview",
    title: "runq: get heavy jobs off your Mac",
    about: "A job queue for a Mac full of coding agents. It runs their builds and tests in throwaway VMs on spare computers.",
    body: `<div class="hero"><h1>Get heavy jobs off the Mac</h1>
<div class="under"><p>My coding agents share one Mac. runq puts their builds and tests in line, and runs what it can in throwaway virtual machines on spare computers.</p><a class="go" href="/how-it-works/">See how it works</a></div></div>
<figure class="day"><div class="scroll" tabindex="0" role="group" aria-label="Chart, scrolls sideways on small screens">${chart()}</div>
<figcaption><output>Each bar is a real job from 23 and 24 December 2026, from the moment it was sent. Pale bars failed or were stopped. Point at one to read it.</output>
<p>At 14:00, 29 jobs came in, and the typical one waited 24 minutes for the Mac. At 03:00, 91 came in, and the typical one that ran on the Mac started at once.</p></figcaption>
<details><summary>Read the day as a table</summary>${hours()}</details></figure>
<section><h2>Why it exists</h2>
<div class="two"><div><h3>Agents test all the time</h3><p>Ten or more agents work at once here. Each runs a test suite after every change. Two suites side by side slow each other down, and tests with a time limit begin to fail.</p></div>
<div><h3>The cloud was the wrong answer</h3><p>Hosted runners want the whole repository with its history. Some of these projects may not leave the house. Two other computers were already here, mostly idle.</p></div>
<div><h3>One of them is a gaming PC</h3><p>So it only helps when nobody uses it. When someone sits down or starts a game, its jobs stop within seconds and run elsewhere.</p></div>
<div><h3>A wrong pass is worse than a wait</h3><p>A test that passes on another machine by mistake hides a bug. runq counts a pass only when the output proves that everything ran.</p></div></div></section>
<section><h2>What it does</h2>
${steps([
  ["Keeps one line", "Large jobs run alone. Up to four small ones run side by side. runq measures each command, so nobody has to say how large it is."],
  ["Sends tests away", "Tests of listed projects go to the workstation by themselves. When it is full or in use, they run on the Mac as before."],
  ["Lets the agent leave", "<code>runq send</code> hands a job to a small server that is always on. The agent stops, and a message wakes it with the result."],
  ["Leaves nothing behind", "Every job gets a new virtual machine without a network. When the job ends, everything it wrote is gone."],
])}</section>
<section><h2>What went wrong</h2><p>These cost the most time to find. Each is fixed, and most have a test.</p>
<div class="two"><div><h3>A place that was never given back</h3><p>A caller could start a job and never read its result. The job kept its place for ever. Four of those would have blocked the server. A review found it. Now the place is free as soon as the VM ends.</p></div>
<div><h3>The result nobody read</h3><p>Two results lay unread for 40 minutes, because an idle agent does not notice that its background command has ended. Now a service writes to the agent, also after a restart.</p></div>
<div><h3>A record written too late</h3><p>A finished job let the next one start before its own record was saved. The queue then decided on old facts, but only sometimes. Two tests that failed at random led to it.</p></div>
<div><h3>Repeats that proved nothing</h3><p>After a failure on the workstation, the whole suite ran again on the Mac. Of 17 repeats that ran to their end, one passed. Now the files that failed run first, and most repeats end there.</p></div></div></section>`,
    next: ["how-it-works", "costs"],
  },
  {
    path: "how-it-works",
    name: "How it works",
    title: "How runq works",
    about: "The path of a job: from the line on the Mac to a throwaway VM and back.",
    body: `${top("How it works", "Three machines, and two ways to run a job. The agent either waits for the result, or hands the job over and stops.")}
<section><h2>Three machines</h2>${map}</section>
<section><h2>Who decides</h2>
${table(["", "runq run", "runq send"], [
  ["Who decides", "runq, on the Mac", "The hub, on the small server"],
  ["Where it runs", "Tests of listed projects: the workstation, else the Mac. All other jobs: the Mac, in line", "The workstation"],
  ["The agent", "Waits for the result", "May stop. A message brings the result"],
  ["The Mac sleeps", "The job ends", "The job goes on"],
  ["The small server is off", "Works", "Does not work"],
])}</section>
<section><h2>The path of a job</h2>
${steps([
  ["Pack", "runq makes one archive of the files git tracks or would add. History, ignored files and secrets stay on the Mac. A file that looks like a secret stops the job."],
  ["Find a place", "The workstation takes six jobs at once. The small server could take three, but takes none for now, because its fan is loud. A project with long jobs never takes the last place."],
  ["Install packages", "This happens outside the VM, and no package may run a script. The result is a disk that later jobs with the same lock file share."],
  ["Start a VM", "QEMU starts a machine with four processors, 4 GB of memory and no network card. An empty job takes about 8 seconds from start to end."],
  ["Run", "The server looks every second: is someone at the PC, is the disk nearly full, did the job write too much? Each of these ends it."],
  ["Return", "The output, the exit code and the folders asked for come back in one archive."],
  ["Forget", "The VM ends, and its disk with it. That disk never had a name, so even a crash leaves nothing."],
])}</section>
<section><h2>Why nothing stays behind</h2><p>A VM sees four layers. It can write to only one of them.</p>
<div class="vm" data-at="idle"><ol><li class="top"><strong>What the job writes</strong><span>new for each VM</span></li><li><strong>The project's files</strong><span>read only, one archive</span></li><li><strong>Installed packages</strong><span>read only, shared by lock file</span></li><li><strong>The system image</strong><span>read only, the same for every job</span></li></ol>
<div class="act" hidden><button type="button">Run a job</button><p role="status"></p></div></div></section>
<section><h2>When does a pass count?</h2><p>Tests that go to the workstation by themselves must prove their pass. Otherwise they run again on the Mac.</p>
<ul><li>The exit code is 0, and the test runner printed its own result.</li><li>No test was left out. A test may need something that only the Mac has.</li><li>The result came back whole.</li></ul>
<p>After a failure, the test files that failed run first on the Mac. If they fail again, that is the answer. If they pass, the whole suite runs, because some tests fail only beside others. The output names each test that passed only at the second try.</p>
<p>A random test that found a breaking case stays failed. A second run would try other cases and hide it.</p></section>
<section><h2>How the line decides</h2>
<div class="two"><div><h3>Small is measured</h3><p>runq records the memory and processor time of each command, with everything it starts. A job is small while it stays under 2.5 GB and 2.5 cores.</p></div>
<div><h3>Small jobs share</h3><p>Another job may join once the first has stayed small for 30 seconds, or at once when its last three runs were small. The Mac must have 40% of its memory free, and a load below its number of cores.</p></div>
<div><h3>Order, with two exceptions</h3><p>The first in line starts first. A command that always takes under 30 seconds may pass, but each waiting job is passed three times at most.</p></div>
<div><h3>What never shares</h3><p>Commands that were large lately and checks that compare pictures run alone. A build starts alone, and others may join if it stays small. Two jobs of one checkout never run together, and neither does the same command in two checkouts.</p></div>
<div><h3>No service on the Mac</h3><p>The line is a folder with numbered tickets and a file lock. Nothing runs in the background, so nothing can be down.</p></div>
<div><h3>Nothing left running</h3><p>When a job is cancelled, every process it started ends too, even one that tried to detach.</p></div></div></section>
<section><h2>When a small job fails beside another</h2><p>The other job may have slowed it down. So a test or browser job that failed runs once more, alone.</p>
<ul><li>If it fails again, that is the answer.</li><li>If it passes, the output says that it passed only at the second try.</li><li>If runq could not read what the first run printed, the failure stands.</li><li>If a random test found a breaking case, the failure stands, and nothing runs again.</li></ul>
<p>Builds and installs never run again by themselves, because the first run may have changed something. When macOS reports that memory is short, sharing turns itself off.</p></section>`,
    next: ["security", "commands"],
  },
  {
    path: "security",
    name: "Security",
    title: "How runq limits trust",
    about: "What may leave the Mac, what a job can reach, and what one server may ask of another.",
    body: `${top("Trust, kept small", "Running code on another computer means trusting more things. Each part of runq may do one job and no more.")}
<section><h2>What may leave the Mac</h2>
<ul><li>Only projects on a list. Each was checked for secrets and personal data before it joined.</li><li>Only files that were read and checked. The archive is made from those bytes, so a file cannot change after its check.</li><li>Never git history, ignored files, or what a link points to.</li><li>A project with private files sends only committed work, without those files.</li></ul></section>
<section><h2>What a job can reach</h2><p>Nothing but its own files. The VM has no network card, runs as a user without rights, and has limits on memory, time, disk and output. QEMU itself may not start other programs.</p></section>
<section><h2>One key between two servers</h2><p>The small server starts jobs on the workstation while the Mac sleeps. For that it has one key, and the key opens one program.</p>
<div class="two"><div><h3>Three requests</h3><p>The program stores a file of a stated size, starts a job from stored files, or deletes them. Every word of a request must fit a fixed form. The program picks all names itself.</p></div>
<div><h3>Eleven refusals</h3><p>A script tries eleven other uses of the key on the real machines: a shell, a second command, file copies, connections onward and back, another user, another address. All are refused.</p></div>
<div><h3>It opens nothing it is sent</h3><p>The workstation never unpacks a job. It passes the files to the VM as raw, read-only disks, and only the VM reads them.</p></div>
<div><h3>Tried with hostile files</h3><p>Archives with links, parent folders, absolute paths, odd names and 200,000 files changed nothing outside the job's own folder.</p></div></div></section>
<section><h2>Reviewed by another model</h2><p>I build this with coding agents. The model that writes a part never reviews it. Two reviews of the servers found eight points each. None was a way out of the VM. All are fixed.</p></section>`,
    next: ["costs", "how-it-works"],
  },
  {
    path: "costs",
    name: "Costs",
    title: "What runq costs",
    about: "Time, memory, disk, power and upkeep of running jobs at home, as measured on one real day.",
    body: `${top("What it costs", "No cloud bill, but not free. These numbers come from the records of 23 and 24 December 2026.")}
<section><h2>Where the time went</h2>
${table(["", "Jobs that started", "Hours of jobs", "Hours in use"], [
  ["Mac", "497", "14.7", "14.5"],
  ["Workstation", "450", "25.0", "8.4"],
  ["Small server", "99", "14.9", "6.9"],
])}
<p>73% of the job hours were not on the Mac. That is not 73% saved, because the same job takes longer on the other machines. Records from 22:15 to 23:04 are missing.</p></section>
<section><h2>Slower, but not in line</h2>
${table(["", "Mac", "Workstation", "Small server"], [
  ["One test suite, the run alone", "18.5 s", "32 s", "92 s"],
  ["An empty job, from start to end", "no VM needed", "8.2 s", "not measured"],
])}
<p>A short job is faster on the Mac when nobody waits there. Sending it away pays off when there is a line.</p></section>
<section><h2>Space and memory</h2>
${table(["", "Workstation", "Small server"], [
  ["Memory of all VMs, at 4 GB each", "24 of 31 GB", "none for now"],
  ["Disk", "9.2 GB", "7.3 GB"],
])}</section>
<section><h2>Power</h2><p>Not measured. From the rated power of the two processors and their hours in use, my estimate is 0.8 kWh for the 18 hours. The rest of each computer comes on top.</p></section>
<section><h2>Upkeep</h2><p>About 5,700 lines of Go and shell, and 2,900 lines of tests. The queue on the Mac is 2,400 of those lines, and the rest is for the servers and the packing. This is the largest cost: a hosted runner would be somebody else's code to fix.</p></section>`,
    next: ["commands", "how-it-works"],
  },
  {
    path: "commands",
    name: "Commands",
    title: "runq commands",
    about: "The runq command line: run, send, wait, log, cancel, jobs, status and share.",
    body: `${top("Commands", "One program with a few words. Its exit code is the exit code of your command.")}
<section><h2>Run a job and wait</h2>
<pre><code><b>runq run</b> --class test -- bun test
<b>runq run</b> --class build --limit 30m -- swift build</code></pre>
<p>The class is build, test, browser or install. A test or browser job may run twice, if it fails beside another job. So its command must be safe to repeat.</p></section>
<section><h2>Run it in a VM</h2>
<pre><code><b>runq run</b> --class browser --image current --bring shots -- bun check.ts</code></pre>
<p>The job runs in a new Linux VM with a copy of this folder. New files in <code>shots</code> come back. It never falls back to the Mac, which would draw other pictures.</p></section>
<section><h2>Hand it over</h2>
<pre><code><b>runq send</b> --limit 30m -- bun test    # prints the id of the job
<b>runq wait</b> &lt;id&gt;                      # its output, files and exit code
<b>runq log</b> &lt;id&gt;                       # its output so far
<b>runq cancel</b> &lt;id&gt;
<b>runq jobs</b></code></pre>
<p>Results stay for 14 days. The Mac may sleep while the job runs.</p></section>
<section><h2>See the line</h2>
<pre><code><b>runq status</b></code></pre>
<p>It shows what runs, what waits and why. Arguments are never shown, because they may hold secrets.</p></section>
<section><h2>Stop jobs from sharing</h2>
<pre><code><b>runq share</b> off    # stricter rules, for the next job that starts
<b>runq share</b> on
<b>runq share</b>        # shows if it is on</code></pre>
<p>When it is off, new commands, browser jobs and builds run alone.</p></section>
<section><h2>Can I use it?</h2><p>The line on the Mac works alone. The virtual machines need your own servers, and their names are part of the code. The <a href="https://github.com/hmrdkn-labs/runq">source on GitHub</a> says what to change. It is free to use under the MIT licence.</p>
<p>It is written in Go and shell, and runs on macOS and Linux. It has nothing to do with the older project of the same name that runs Docker images in QEMU.</p></section>`,
    next: ["how-it-works", "security"],
  },
];

// Out ----------------------------------------------------------------------------------------------

rmSync(dist, { recursive: true, force: true });
mkdirSync(join(dist, "assets/fonts"), { recursive: true });
const hash = (b: string | Buffer) => new Bun.CryptoHasher("sha256").update(b).digest("hex").slice(0, 8);
let css = read(join(src, "style.css"));
for (const file of readdirSync(join(src, "assets/fonts"))) {
  const b = readFileSync(join(src, "assets/fonts", file));
  const name = file.endsWith(".txt") ? file : file.replace(/\.(\w+)$/, `.${hash(b)}.$1`);
  writeFileSync(join(dist, "assets/fonts", name), b);
  css = css.replaceAll(`/assets/fonts/${file}`, `/assets/fonts/${name}`);
}
const put = (name: string, ext: string, text: string) => {
  const path = `/assets/${name}.${hash(text)}.${ext}`;
  writeFileSync(join(dist, path), text);
  return path;
};
const cssPath = put("style", "css", css);
const jsPath = put("page", "js", read(join(src, "page.js")));
const font = /\/assets\/fonts\/barlow-700[^"]*/.exec(css)?.[0];
const sha = (await Bun.$`git rev-parse --short HEAD`.cwd(root).text()).trim();

const frame = (page: Page) => {
  const url = `${site}/${page.path ? `${page.path}/` : ""}`;
  const at = (p: Page) => `/${p.path ? `${p.path}/` : ""}`;
  return `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>${page.title}</title>
<meta name="description" content="${page.about}">
<link rel="canonical" href="${url}">
<meta property="og:title" content="${page.title}">
<meta property="og:description" content="${page.about}">
<meta property="og:url" content="${url}">
<meta property="og:type" content="website">
<meta property="og:image" content="${site}/og.png">
<meta name="twitter:card" content="summary_large_image">
<meta name="author" content="Hamardikan">
<link rel="icon" href="/favicon.svg" type="image/svg+xml">
<link rel="preload" href="${font}" as="font" type="font/woff2" crossorigin>
<link rel="stylesheet" href="${cssPath}">
<script src="${jsPath}" defer></script>
</head>
<body${page.path ? ' class="page"' : ""}>
<a class="skip" href="#main">Skip to the text</a>
<header><a class="brand" href="/">${mark}runq</a><nav aria-label="Pages"><ul>${pages.filter((p) => p.path).map((p) => `<li><a href="${at(p)}"${p === page ? ' aria-current="page"' : ""}>${p.name}</a></li>`).join("")}<li><a href="https://github.com/hmrdkn-labs/runq">Source</a></li></ul></nav></header>
<main id="main">
${page.body}
${page.next.length ? `<nav class="next" aria-label="Read next">${page.next.map((path) => pages.find((p) => p.path === path)!).map((p) => `<a href="${at(p)}">${p.name}</a>`).join("")}</nav>` : ""}
</main>
<footer><p>Designed and built by <a href="https://hamardikan.com">Hamardikan</a>, with coding agents.</p><p>Version ${sha}</p></footer>
</body>
</html>
`;
};
for (const page of pages) {
  mkdirSync(join(dist, page.path), { recursive: true });
  writeFileSync(join(dist, page.path, "index.html"), frame(page));
}
writeFileSync(join(dist, "404.html"), frame({ path: "404", name: "", title: "Page not found | runq", about: "This page does not exist.", body: top("Not here", "This page does not exist. The pages of runq are in the menu above."), next: ["how-it-works"] }));
writeFileSync(join(dist, "robots.txt"), `User-agent: *\nAllow: /\nSitemap: ${site}/sitemap.xml\n`);
writeFileSync(join(dist, "sitemap.xml"), `<?xml version="1.0" encoding="UTF-8"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">${pages.map((p) => `<url><loc>${site}/${p.path ? `${p.path}/` : ""}</loc></url>`).join("")}</urlset>\n`);
for (const file of ["_headers", "favicon.svg", "og.png"]) cpSync(join(src, file), join(dist, file), { force: true });
