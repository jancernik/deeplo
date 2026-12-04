"use strict";

(() => {
  const regions = [...document.querySelectorAll("[data-live]")];
  const timers = new Map();
  const inFlight = new Map();

  // Aborts the previous refresh so a stale response never lands last.
  const refresh = async (region) => {
    inFlight.get(region)?.abort();
    const controller = new AbortController();
    inFlight.set(region, controller);
    const response = await fetch(region.dataset.partial, { signal: controller.signal });
    if (response.status === 401) {
      location.reload();
    } else if (response.ok) {
      region.innerHTML = await response.text();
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
