import react from "@vitejs/plugin-react";
import { defineConfig } from "vite";

export default defineConfig({
  base: process.env.BASE_PATH ?? "/latchdb/",
  plugins: [react()],
  build: {
    assetsInlineLimit: 100_000, // fonts go into the style sheet
    modulePreload: false,
    rollupOptions: { output: { codeSplitting: false } },
  },
});
