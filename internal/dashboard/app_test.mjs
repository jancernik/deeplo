import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import vm from "node:vm";

const source = readFileSync(new URL("static/app.js", import.meta.url), "utf8");

// Runs app.js with fake timers on a page with one live region.
const load = (t) => {
  t.mock.timers.enable({ apis: ["setTimeout", "setInterval"] });
  const listeners = {};
  const region = { dataset: { live: "run", partial: "/?partial=1" }, innerHTML: "" };
  const page = {
    fetches: 0,
    send: (type) => listeners[type]?.forEach((listener) => listener()),
  };
  vm.runInNewContext(source, {
    document: {
      querySelectorAll: () => [region],
      querySelector: () => null,
      addEventListener: () => {},
    },
    EventSource: class {
      addEventListener(type, listener) {
        (listeners[type] ??= []).push(listener);
      }
    },
    fetch: async () => {
      page.fetches++;
      return { status: 200, ok: true, text: async () => "" };
    },
    AbortController,
    setTimeout,
    setInterval,
  });
  return page;
};

test("a burst of events refreshes once", (t) => {
  const page = load(t);
  for (let i = 0; i < 10; i++) page.send("run");
  t.mock.timers.tick(300);
  assert.equal(page.fetches, 1);
});

test("continuous events still refresh", (t) => {
  const page = load(t);
  for (let second = 1; second <= 61; second++) {
    const before = page.fetches;
    for (let step = 0; step < 5; step++) {
      page.send("run");
      t.mock.timers.tick(200);
    }
    assert.ok(page.fetches > before, `no refresh during second ${second}`);
  }
});
