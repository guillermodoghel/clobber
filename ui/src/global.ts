// The script tag entry: core plus the vanilla widgets, bundled into one IIFE as window.ClobberUI.
//
// React is deliberately absent. A page that drops the kit in with a script tag has no bundler
// and no React, and pulling one in through a global build would be a megabyte of somebody else's
// framework to draw an order book.
export * from "./core/index.js";
export * from "./vanilla/index.js";
