import { defineConfig } from "vitest/config";

export default defineConfig({
    test: {
        globals: true,
        environment: "node",
        // gives each test file a disposable home directory; see test/isolatedHome.ts
        setupFiles: ["./test/isolatedHome.ts"],
    },
});
