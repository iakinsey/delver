import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { tileRequests, useNetworkTiles } from "./networkTiles";

let requests, active, peak, failDecode;
const snapshot = { id: "fixture", format: 2 };
const size = { width: 800, height: 650 };
const camera = { x: 0.5, y: 0.5, zoom: 4 };
let call;
beforeEach(() => {
  vi.useFakeTimers();
  requests = [];
  active = 0;
  peak = 0;
  failDecode = false;
  vi.stubGlobal(
    "Image",
    class {
      set src(value) {
        queueMicrotask(() => (failDecode ? this.onerror?.() : this.onload?.()));
      }
    },
  );
  call = vi.fn(
    (action, data, signal) =>
      new Promise((resolve, reject) => {
        const work = { data, signal, aborted: false };
        requests.push(work);
        active++;
        peak = Math.max(peak, active);
        let timer;
        const finish = () => {
          signal.removeEventListener("abort", abort);
          active--;
        };
        const abort = () => {
          work.aborted = true;
          clearTimeout(timer);
          // Cancellation is asynchronous: a slot must remain occupied until settled.
          setTimeout(() => {
            finish();
            reject(new DOMException("Aborted", "AbortError"));
          }, 40);
        };
        timer = setTimeout(() => {
          finish();
          resolve({ png: "fixture" });
        }, 200);
        signal.addEventListener("abort", abort, { once: true });
      }),
  );
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});
async function advance(ms) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}
function mount(initial = {}) {
  return renderHook(
    (p) =>
      useNetworkTiles(
        call,
        p.snapshot,
        p.camera,
        size,
        p.selected,
        p.reconnect,
      ),
    {
      initialProps: { snapshot, camera, selected: 0, reconnect: 0, ...initial },
    },
  );
}

it("retains every still-needed request through repeated camera movement", async () => {
  const hook = mount();
  await advance(120);
  for (let i = 1; i <= 10; i++) {
    await advance(150);
    hook.rerender({
      snapshot,
      camera: { ...camera, x: 0.5 + i * 0.0001 },
      selected: 0,
      reconnect: 0,
    });
  }
  await advance(2000);
  const expected = tileRequests(
    { ...camera, x: 0.501 },
    size.width,
    size.height,
  ).length;
  expect(requests).toHaveLength(expected);
  expect(requests.filter((r) => r.aborted)).toHaveLength(0);
  expect(hook.result.current.tiles).toHaveLength(expected);
  expect(peak).toBeLessThanOrEqual(3);
  hook.unmount();
});

it("aborts obsolete tiles without exceeding three outstanding requests", async () => {
  const hook = mount();
  await advance(120);
  hook.rerender({
    snapshot,
    camera: { x: 0.9, y: 0.9, zoom: 100 },
    selected: 7,
    reconnect: 0,
  });
  await advance(2000);
  expect(requests.some((r) => r.aborted)).toBe(true);
  expect(peak).toBeLessThanOrEqual(3);
  expect(
    hook.result.current.tiles.every((t) => t.host === 0 || t.host === 7),
  ).toBe(true);
  hook.unmount();
  await advance(100);
  expect(active).toBe(0);
});

it("isolates snapshot changes and reconnects from late responses", async () => {
  const hook = mount();
  await advance(120);
  const next = { id: "next", format: 2 };
  hook.rerender({ snapshot: next, camera, selected: 0, reconnect: 1 });
  await advance(2000);
  expect(hook.result.current.tiles.length).toBeGreaterThan(0);
  expect(hook.result.current.tiles.every((t) => t.snapshot === "next")).toBe(
    true,
  );
  expect(peak).toBeLessThanOrEqual(3);
  hook.unmount();
});

it("bounds decoded tiles and exposes decode errors without endless retries", async () => {
  const hook = mount();
  for (let i = 0; i < 12; i++) {
    hook.rerender({
      snapshot,
      camera: { x: 0.15 + i * 0.06, y: 0.5, zoom: 100 },
      selected: 0,
      reconnect: 0,
    });
    await advance(2000);
    expect(hook.result.current.tiles.length).toBeLessThanOrEqual(48);
  }
  failDecode = true;
  hook.rerender({
    snapshot,
    camera: { x: 0.5, y: 0.5, zoom: 1000 },
    selected: 0,
    reconnect: 0,
  });
  await advance(2000);
  expect(hook.result.current.error).toBe("Graph tile decoding failed");
  const count = requests.length;
  await advance(2000);
  expect(requests).toHaveLength(count);
  hook.unmount();
});
