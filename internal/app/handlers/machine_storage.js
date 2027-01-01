(() => {
  const own = "PREFIX";
  const wrap = (all) => {
    const names = () => Object.keys(all).filter((n) => n.startsWith(own)).map((n) => n.slice(own.length));
    const methods = {
      getItem: (n) => all.getItem(own + n),
      setItem: (n, v) => all.setItem(own + n, v),
      removeItem: (n) => all.removeItem(own + n),
      key: (i) => names()[i] ?? null,
      clear: () => names().forEach((n) => all.removeItem(own + n)),
    };
    return new Proxy({}, {
      get: (_, n) => typeof n === "symbol" ? undefined : n === "length" ? names().length : methods[n] ?? all.getItem(own + n) ?? undefined,
      set: (_, n, v) => { all.setItem(own + String(n), v); return true; },
      has: (_, n) => typeof n === "string" && (n in methods || n === "length" || all.getItem(own + n) !== null),
      deleteProperty: (_, n) => { all.removeItem(own + String(n)); return true; },
      ownKeys: () => names(),
      getOwnPropertyDescriptor: (_, n) => {
        const value = typeof n === "string" ? all.getItem(own + n) : null;
        return value === null ? undefined : { value, writable: true, enumerable: true, configurable: true };
      },
    });
  };
  for (const name of ["localStorage", "sessionStorage"]) {
    let all;
    try { all = window[name]; } catch { continue; } // switched off in this browser
    if (all) Object.defineProperty(window, name, { value: wrap(all), configurable: true });
  }
  if (window.IDBFactory) {
    for (const call of ["open", "deleteDatabase"]) {
      const real = IDBFactory.prototype[call];
      IDBFactory.prototype[call] = function (name, ...more) { return real.call(this, own + name, ...more); };
    }
  }
})();
