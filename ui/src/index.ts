// @clobber/ui: live market components for a Clobber environment.
//
// Three layers, and a host picks the one it wants. `core` is the wire: a feed client that owns
// reconnection, the book, the prev chain and the resync. `vanilla` is the components, as plain
// DOM. The React exports at the top level are wrappers over the same widgets.
export * from "./core/index.js";
export * from "./vanilla/index.js";
export * from "./hooks.js";
export * from "./components.js";
