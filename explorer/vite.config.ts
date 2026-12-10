import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// Served by warden at /_explorer/ and embedded into the binary. File names are
// fixed (no hashes) so Easy Auth can exclude exactly these paths.
export default defineConfig({
  base: "/_explorer/",
  plugins: [react()],
  build: {
    outDir: "../warden/explorer/dist",
    emptyOutDir: true,
    assetsInlineLimit: 0,
    chunkSizeWarningLimit: 800, // MSAL is most of it
    rollupOptions: {
      output: {
        entryFileNames: "assets/app.js",
        chunkFileNames: "assets/app-[name].js",
        assetFileNames: "assets/app[extname]",
      },
    },
  },
  server: {
    // npm run dev: proxy the API to a local sqliteless (docker compose up)
    proxy: { "^/(?!_explorer).*": "http://localhost:7775" },
  },
});
