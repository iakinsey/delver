import { useEffect, useRef, useState } from "react";

export function tileRequests(camera, width, height) {
  if (!(width > 0 && height > 0)) return [];
  const unit = Math.min(width, height) * camera.zoom;
  let z = Math.max(0, Math.min(16, Math.floor(Math.log2(unit / 256))));
  const at = (level) => {
    const grid = 2 ** level;
    const left = Math.max(0, Math.floor((camera.x - width / unit / 2) * grid));
    const top = Math.max(0, Math.floor((camera.y - height / unit / 2) * grid));
    const right = Math.min(
      grid - 1,
      Math.floor((camera.x + width / unit / 2) * grid),
    );
    const bottom = Math.min(
      grid - 1,
      Math.floor((camera.y + height / unit / 2) * grid),
    );
    return {
      left,
      top,
      right,
      bottom,
      count: Math.max(0, right - left + 1) * Math.max(0, bottom - top + 1),
    };
  };
  while (z > 0 && at(z).count > 36) z--;
  const { left, top, right, bottom } = at(z);
  const requests = [{ z: 0, x: 0, y: 0 }];
  for (let x = left; x <= right; x++)
    for (let y = top; y <= bottom; y++)
      if (z || x || y) requests.push({ z, x, y });
  return requests;
}

export function tileGeometry(tile, camera, width, height) {
  const unit = Math.min(width, height) * camera.zoom;
  const grid = 2 ** tile.z;
  return {
    x: (tile.x / grid - camera.x) * unit + width / 2,
    y: (tile.y / grid - camera.y) * unit + height / 2,
    size: unit / grid,
  };
}

// Only decoded tiles near the camera are retained. Geometry is immutable: old
// tiles transform immediately during a gesture while finer pixels load.
export function useNetworkTiles(
  call,
  snapshot,
  camera,
  size,
  selected,
  reconnect,
) {
  const cache = useRef(new Map());
  const scheduler = useRef({
    active: new Map(),
    wanted: new Map(),
    mounted: false,
  });
  const [version, setVersion] = useState(0),
    [error, setError] = useState("");
  const id = snapshot?.id,
    format = snapshot?.format;
  useEffect(() => {
    const state = scheduler.current;
    state.mounted = true;
    const generation = {};
    state.generation = generation;
    state.wanted.clear();
    for (const work of state.active.values()) work.ctrl.abort();
    cache.current.clear();
    setError("");
    state.pump = () => {
      if (!state.mounted) return;
      for (const [key, job] of state.wanted) {
        if (state.active.size >= 3) break;
        if (cache.current.has(key) || state.active.has(key) || job.started)
          continue;
        job.started = true;
        const ctrl = new AbortController();
        const work = { ctrl, job };
        state.active.set(key, work);
        const current = () =>
          state.mounted &&
          !ctrl.signal.aborted &&
          state.generation === job.generation &&
          state.wanted.get(key) === job;
        (async () => {
          try {
            const data = await job.call(
              "tile",
              {
                snapshot: job.id,
                z: job.z,
                x: job.x,
                y: job.y,
                selected_host: job.host,
              },
              ctrl.signal,
            );
            if (!current()) return;
            const image = await new Promise((resolve, reject) => {
              const img = new Image();
              img.onload = () => resolve(img);
              img.onerror = () => reject(Error("Graph tile decoding failed"));
              img.src = `data:image/png;base64,${data.png}`;
            });
            if (!current()) return;
            cache.current.set(key, { ...job, image, snapshot: job.id });
            while (cache.current.size > 48)
              cache.current.delete(cache.current.keys().next().value);
            setVersion((v) => v + 1);
            setError("");
          } catch (e) {
            if (current()) setError(e.message);
          } finally {
            if (state.active.get(key) === work) state.active.delete(key);
            state.pump();
          }
        })();
      }
    };
    return () => {
      state.mounted = false;
      state.wanted.clear();
      for (const work of state.active.values()) work.ctrl.abort();
    };
  }, [call, id, format, reconnect]);
  useEffect(() => {
    const timer = setTimeout(() => {
      const state = scheduler.current;
      const wanted = new Map();
      if (id && format === 2)
        for (const tile of tileRequests(camera, size.width, size.height)) {
          // Keep the neutral overview while a different selection loads.
          for (const host of tile.z === 0 && selected
            ? [0, selected]
            : [selected || 0]) {
            const key = `${id}:${tile.z}:${tile.x}:${tile.y}:${host}`;
            const previous = cache.current.get(key);
            if (previous) {
              cache.current.delete(key);
              cache.current.set(key, previous);
            }
            const active = state.active.get(key);
            const old = state.wanted.get(key);
            // Needed requests survive camera changes. Aborted requests still
            // occupy their slot until settled, then their replacement can start.
            wanted.set(
              key,
              active &&
                !active.ctrl.signal.aborted &&
                active.job.generation === state.generation
                ? active.job
                : old && !old.started
                  ? old
                  : {
                      ...tile,
                      host,
                      key,
                      id,
                      call,
                      generation: state.generation,
                      started: false,
                    },
            );
          }
        }
      state.wanted = wanted;
      for (const [key, work] of state.active)
        if (!wanted.has(key)) work.ctrl.abort();
      state.pump();
    }, 100);
    return () => clearTimeout(timer);
  }, [call, id, format, camera, size, selected, reconnect]);
  const tiles = selectDrawTiles(
    cache.current.values(),
    id,
    selected,
    camera,
    size.width,
    size.height,
  );
  void version;
  return { tiles, error };
}

export function selectDrawTiles(values, id, selected, camera, width, height) {
  const maxLevel = Math.max(
    0,
    ...tileRequests(camera, width, height).map((t) => t.z),
  );
  const tiles = [...values]
    .filter(
      (t) =>
        t.snapshot === id &&
        t.z <= maxLevel &&
        (t.host === 0 || t.host === (selected || 0)),
    )
    .sort((a, b) => a.z - b.z || a.host - b.host);
  return tiles;
}
