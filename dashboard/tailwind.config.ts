import type { Config } from "tailwindcss";

// The palette is the public site's design system, "The Matching Instrument"
// (site/landing/design/clobber.css, guide in docs/design-system.md). The token
// NAMES stay as they were: they are used semantically across ~66 files (ink is
// always the page ground, panel the raised surface, fg the text), so the light
// theme is the same structure with the site's values, not a rename.
//
//   ink    paper        the page ground, and the recessed surface (inputs, code)
//   panel  surface      raised: panels, buttons, sticky cells
//   edge   rule
//   fg     ink          text, and the primary action's fill
//   dim    muted        secondary text, 5.5:1 on paper
//   accent bid          positive, 4.8:1 on paper
//   danger ask          negative, 4.5:1 on paper
//   signal signal       a MARK only: 1.6:1 on paper, so it never carries text
const config: Config = {
  content: ["./src/**/*.{ts,tsx}"],
  theme: {
    extend: {
      colors: {
        ink: "#F4F3EE",
        panel: "#FFFFFF",
        edge: "#D3D7D3",
        fg: "#142029",
        dim: "#56646D",
        accent: "#167A5B",
        danger: "#BD493B",
        signal: "#F0BB48",
      },
      // The site's two families and its radii. 2, 4, 6: nothing is a pill and
      // nothing is a rounded card.
      fontFamily: {
        sans: ["var(--font-archivo)", "system-ui", "-apple-system", "Segoe UI", "sans-serif"],
        mono: [
          "var(--font-plex-mono)",
          "ui-monospace",
          "SFMono-Regular",
          "Menlo",
          "Consolas",
          "monospace",
        ],
      },
      borderRadius: {
        DEFAULT: "2px",
        sm: "2px",
        md: "4px",
        lg: "6px",
        xl: "6px",
      },
      // The only shadow in the system, and it is only for things that float.
      boxShadow: {
        float: "0 8px 24px rgba(20,32,41,.16), 0 1px 2px rgba(20,32,41,.12)",
      },
    },
  },
  plugins: [],
};

export default config;
