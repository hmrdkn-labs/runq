// The chart names the job under the pointer. Everything on the page can be read without this file.
const chart = document.querySelector(".day svg");
if (chart) {
  const said = document.querySelector(".day output");
  const first = said.textContent;
  let on = null;
  const show = (bar) => {
    if (bar === on) return;
    on?.classList.remove("on");
    on = bar;
    on?.classList.add("on");
    said.textContent = bar ? bar.dataset.job : first;
  };
  const near = (e) => {
    const hit = document.elementFromPoint(e.clientX, e.clientY);
    show(hit?.dataset?.job ? hit : null);
  };
  chart.addEventListener("pointermove", near);
  chart.addEventListener("pointerdown", near);
  chart.addEventListener("pointerleave", (e) => { if (e.pointerType === "mouse") show(null); });
}

const vm = document.querySelector(".vm");
if (vm) {
  const button = vm.querySelector("button");
  const said = vm.querySelector("[role=status]");
  const steps = {
    idle: ["Run a job", "A new VM starts with an empty layer on top."],
    run: ["End the VM", "The job writes only to the top layer. The three below cannot change."],
    gone: ["Start the next VM", "The top layer is gone, with everything the job wrote."],
  };
  const after = { idle: "run", run: "gone", gone: "idle" };
  const set = (at) => {
    vm.dataset.at = at;
    [button.textContent, said.textContent] = steps[at];
  };
  vm.querySelector(".act").hidden = false;
  set("idle");
  button.addEventListener("click", () => set(after[vm.dataset.at]));
}
