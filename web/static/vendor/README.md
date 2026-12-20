Vendored front-end dependencies (served from the binary, no CDN).

- `xterm/` — `@xterm/xterm@5.5.0` (`lib/xterm.js`, `css/xterm.css`) and
  `@xterm/addon-fit@0.10.0` (`lib/addon-fit.js`), MIT (`xterm/LICENSE`).
  Taken from the npm registry tarballs after checking their `dist.integrity`
  sha512; only the `//# sourceMappingURL` lines were removed (maps not shipped).

Fonts live in `../fonts/` (SIL OFL 1.1).
