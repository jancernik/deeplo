import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import vm from "node:vm";

const source = readFileSync(new URL("static/app.js", import.meta.url), "utf8");

const fakeElement = (dataset = {}) => ({
  dataset,
  style: {},
  setAttribute() {},
  removeAttribute() {},
  addEventListener() {},
  getBoundingClientRect: () => ({ top: 0, bottom: 0, left: 0, width: 0, height: 0 }),
});

// Runs app.js with fake timers on a page with one live region.
const load = (t) => {
  t.mock.timers.enable({ apis: ["setTimeout", "setInterval"] });
  const listeners = {};
  const documentListeners = {};
  const region = { dataset: { live: "run", partial: "/?partial=1" }, innerHTML: "", querySelectorAll: () => [] };
  const page = {
    fetches: 0,
    confirms: [],
    answer: true,
    send: (type) => listeners[type]?.forEach((listener) => listener()),
    dispatch: (type, event) => documentListeners[type]?.forEach((listener) => listener(event)),
  };
  vm.runInNewContext(source, {
    document: {
      createElement: () => (page.tooltip = fakeElement()),
      body: { append() {} },
      documentElement: fakeElement(),
      querySelectorAll: () => [region],
      querySelector: () => null,
      addEventListener: (type, listener) => (documentListeners[type] ??= []).push(listener),
    },
    window: {
      addEventListener() {},
      confirm: (message) => {
        page.confirms.push(message);
        return page.answer;
      },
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

// Returns a submit event for a form, sent by submitter when given.
const submitEvent = (formMessage, submitterMessage) => {
  const event = {
    target: { dataset: { confirm: formMessage } },
    submitter: submitterMessage === undefined ? null : { dataset: { confirm: submitterMessage } },
    prevented: false,
    preventDefault: () => (event.prevented = true),
  };
  return event;
};

test("a submit asks the form's confirmation", (t) => {
  const page = load(t);
  const event = submitEvent("Deploy web to vm-1?");
  page.dispatch("submit", event);
  assert.deepEqual(page.confirms, ["Deploy web to vm-1?"]);
  assert.equal(event.prevented, false);
});

test("a submit button's confirmation replaces the form's", (t) => {
  const page = load(t);
  page.answer = false;
  const event = submitEvent("Deploy web to vm-1?", "Pull the newest images and deploy web to vm-1?");
  page.dispatch("submit", event);
  assert.deepEqual(page.confirms, ["Pull the newest images and deploy web to vm-1?"]);
  assert.equal(event.prevented, true);
});

test("a tap on a badge toggles its tooltip", (t) => {
  const page = load(t);
  const badge = fakeElement({ tip: "Automatic deploys are paused." });
  const tap = { pointerType: "touch", target: { closest: () => badge } };
  assert.equal(page.tooltip.hidden, true);
  page.dispatch("pointerup", tap);
  assert.equal(page.tooltip.hidden, false);
  assert.equal(page.tooltip.textContent, "Automatic deploys are paused.");
  page.dispatch("pointerup", tap);
  assert.equal(page.tooltip.hidden, true);
});
