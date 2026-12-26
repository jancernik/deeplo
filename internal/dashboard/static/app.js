"use strict";

(() => {
  const regions = [...document.querySelectorAll("[data-live]")];
  const timers = new Map();
  const inFlight = new Map();

  // One tooltip on the body, because tables clip what overflows them.
  const tooltip = document.createElement("div");
  tooltip.id = "tooltip";
  tooltip.className = "tooltip";
  tooltip.role = "tooltip";
  tooltip.hidden = true;
  document.body.append(tooltip);
  let tipped = null;

  const placeTip = () => {
    if (!tipped) return;
    const gap = 4;
    const edge = 8;
    const badge = tipped.getBoundingClientRect();
    const tip = tooltip.getBoundingClientRect();
    const left = badge.left + (badge.width - tip.width) / 2;
    const above = badge.top - tip.height - gap;
    tooltip.style.left = `${Math.max(edge, Math.min(left, document.documentElement.clientWidth - tip.width - edge))}px`;
    tooltip.style.top = `${above >= edge ? above : badge.bottom + gap}px`;
  };
  const showTip = (badge) => {
    tipped?.removeAttribute("aria-describedby");
    tipped = badge;
    tooltip.hidden = !badge;
    if (!badge) return;
    tooltip.textContent = badge.dataset.tip;
    badge.setAttribute("aria-describedby", tooltip.id);
    // Measures from the left edge, where the text gets its full width.
    tooltip.style.left = "0";
    placeTip();
  };
  const tipTarget = (event) => event.target.closest?.("[data-tip]") ?? null;

  // Moves an open tooltip to the matching badge of the updated region.
  const keepTip = (region, update) => {
    const index = [...region.querySelectorAll("[data-tip]")].indexOf(tipped);
    const text = tipped?.dataset.tip;
    update();
    if (index < 0) return;
    const badge = region.querySelectorAll("[data-tip]")[index];
    showTip(badge?.dataset.tip === text ? badge : null);
  };

  document.addEventListener("pointerover", (event) => {
    if (event.pointerType === "mouse") showTip(tipTarget(event));
  });
  document.documentElement.addEventListener("pointerleave", (event) => {
    if (event.pointerType === "mouse") showTip(null);
  });
  document.addEventListener("pointerup", (event) => {
    if (event.pointerType === "mouse") return;
    const badge = tipTarget(event);
    showTip(badge === tipped ? null : badge);
  });
  document.addEventListener("focusin", (event) => {
    if (event.target.matches(":focus-visible")) showTip(tipTarget(event));
  });
  document.addEventListener("focusout", (event) => {
    if (event.target === tipped) showTip(null);
  });
  document.addEventListener("keydown", (event) => {
    if (event.key === "Escape") showTip(null);
  });
  document.addEventListener("scroll", placeTip, { capture: true, passive: true });
  window.addEventListener("resize", placeTip);

  // Aborts the previous refresh so a stale response never lands last.
  const refresh = async (region) => {
    inFlight.get(region)?.abort();
    const controller = new AbortController();
    inFlight.set(region, controller);
    const response = await fetch(region.dataset.partial, { signal: controller.signal });
    if (response.status === 401) {
      location.reload();
    } else if (response.ok) {
      const html = await response.text();
      keepTip(region, () => { region.innerHTML = html; });
    }
  };

  // Collapses bursts of events into one fetch per region, 300 ms after the first.
  const schedule = (region) => {
    if (timers.has(region)) return;
    timers.set(region, setTimeout(() => {
      timers.delete(region);
      refresh(region).catch(() => {});
    }, 300));
  };
  const refreshAll = () => regions.forEach(schedule);

  if (regions.length > 0) {
    const events = new EventSource("/events");
    const types = new Set(regions.flatMap((region) => region.dataset.live.split(" ")));
    for (const type of types) {
      events.addEventListener(type, () => {
        regions.filter((region) => region.dataset.live.split(" ").includes(type)).forEach(schedule);
      });
    }
    // Events may have been missed while disconnected.
    let disconnected = false;
    events.addEventListener("error", () => { disconnected = true; });
    events.addEventListener("open", () => {
      if (disconnected) refreshAll();
      disconnected = false;
    });
    // Keeps relative times current.
    setInterval(refreshAll, 60000);
  }

  const log = document.querySelector("[data-log-stream]");
  if (log) {
    const stream = new EventSource(log.dataset.logStream);
    // Every connection replays the log from the start.
    stream.addEventListener("open", () => { log.textContent = ""; });
    stream.addEventListener("log", (event) => {
      const atBottom = window.innerHeight + window.scrollY >= document.body.scrollHeight - 8;
      log.append(JSON.parse(event.data));
      if (atBottom) window.scrollTo(0, document.body.scrollHeight);
    });
    stream.addEventListener("done", () => {
      stream.close();
      refreshAll();
    });
  }

  document.addEventListener("change", (event) => {
    if (event.target.form?.hasAttribute("data-submit-on-change")) event.target.form.requestSubmit();
  });

  document.addEventListener("submit", (event) => {
    const message = event.submitter?.dataset.confirm ?? event.target.dataset.confirm;
    if (message && !window.confirm(message)) event.preventDefault();
  });
})();
