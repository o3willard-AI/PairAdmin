// jsdom polyfills for tests that drive the REAL @xterm/xterm (rather than the
// FakeTerminal the component tests mock it with).
//
// xterm.js needs two browser APIs jsdom does not implement:
//   - window.matchMedia — the DPR service registers a resolution media query
//     during open(), and a missing matchMedia makes open() throw
//     ("this._parentWindow.matchMedia is not a function"), which would leave
//     the terminal unopened. xterm.js only answers terminal queries (OSC 11
//     background, DA1, …) once it is open, so an unopened terminal would make
//     every assertion here fail for the wrong reason.
//   - canvas 2d context — CharSizeService measures a character cell with
//     measureText(). jsdom logs "Not implemented" and returns null, so a
//     minimal stub keeps the measurement (and therefore open()) working.
//
// Shared so the real-xterm suites agree on the environment; see
// TerminalPreview.osc11.test.tsx.
export function installRealXtermPolyfills(): void {
  if (typeof window.matchMedia !== "function") {
    const mediaQueryList = (query: string) =>
      ({
        matches: false,
        media: query,
        onchange: null,
        addListener: () => {},
        removeListener: () => {},
        addEventListener: () => {},
        removeEventListener: () => {},
        dispatchEvent: () => false,
      }) as unknown as MediaQueryList;

    Object.defineProperty(window, "matchMedia", {
      value: mediaQueryList,
      writable: true,
      configurable: true,
    });
  }

  const context2d = {
    // 8px per character is arbitrary but stable — only the ratio between the
    // measured cell and the container size matters to FitAddon.
    measureText: (text: string) => ({ width: (text?.length ?? 1) * 8 }),
    fillText: () => {},
    getImageData: () => ({ data: new Uint8ClampedArray(4) }),
    putImageData: () => {},
    setTransform: () => {},
    save: () => {},
    restore: () => {},
    scale: () => {},
    translate: () => {},
    clearRect: () => {},
    fillRect: () => {},
    drawImage: () => {},
    createLinearGradient: () => ({ addColorStop: () => {} }),
  };

  Object.defineProperty(HTMLCanvasElement.prototype, "getContext", {
    value: (() => context2d) as unknown as HTMLCanvasElement["getContext"],
    writable: true,
    configurable: true,
  });
}
