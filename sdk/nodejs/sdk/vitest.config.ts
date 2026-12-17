import { defineConfig } from "vitest/config";

export default defineConfig({
    test: {
        globals: true,
        environment: "node",
        // run before each test file, in this order: the first empties the module cache, and
        // the second gives the file a disposable home directory. see the comments in each.
        setupFiles: ["./test/freshModules.ts", "./test/isolatedHome.ts"],
        sequence: {setupFiles: "list"},
    },
});
