// checks what the package's build produces, with the project's own tsup configuration.
// the other suites run the sources through vitest, so they say nothing about the files
// that are published. each build runs on a disposable copy of the project, and the built
// package is loaded in a child process so that the real sdk modules stay out of this one.

import {afterAll, beforeAll, describe, expect, it, vi} from "vitest";
import {ChildProcess, execFileSync, spawn} from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import ts from "typescript";

const project = path.resolve(__dirname, "..");
const tsup = path.join(project, "node_modules", "tsup", "dist", "cli-default.js");
const copies: string[] = [];

const copyProject = (): string => {
    const copy = fs.mkdtempSync(path.join(os.tmpdir(), "zrok2-sdk-build-"));
    copies.push(copy);
    for (const name of ["package.json", "tsconfig.json", "tsup.config.ts", "src"]) {
        fs.cpSync(path.join(project, name), path.join(copy, name), {recursive: true});
    }
    fs.symlinkSync(path.join(project, "node_modules"), path.join(copy, "node_modules"), "junction");
    return copy;
};

// the copy doubles as the child's home, so nothing it runs can reach the real one.
const childEnv = (copy: string) => ({...process.env, HOME: copy, USERPROFILE: copy});

const runNode = (copy: string, ...args: string[]): string =>
    execFileSync(process.execPath, args, {cwd: copy, env: childEnv(copy), encoding: "utf8"});

const compilerOptions: ts.CompilerOptions = {
    module: ts.ModuleKind.Node16,
    moduleResolution: ts.ModuleResolutionKind.Node16,
    target: ts.ScriptTarget.ES2022,
    strict: true,
    noEmit: true,
    skipLibCheck: true,
    types: ["node"],
};

type Exports = {names: string[]; values: string[]};

// returns, for each file, the names it exports and the subset that can be used as values.
const exportsOf = (...files: string[]): Exports[] => {
    const program = ts.createProgram(files, compilerOptions);
    const checker = program.getTypeChecker();
    const isValue = (symbol: ts.Symbol) => {
        const target = symbol.flags & ts.SymbolFlags.Alias ? checker.getAliasedSymbol(symbol) : symbol;
        return (target.flags & ts.SymbolFlags.Value) !== 0;
    };
    return files.map((file) => {
        const symbols = checker.getExportsOfModule(checker.getSymbolAtLocation(program.getSourceFile(file)!)!);
        return {names: symbols.map((s) => s.name).sort(), values: symbols.filter(isValue).map((s) => s.name).sort()};
    });
};

afterAll(() => {
    for (const copy of copies) {
        fs.rmSync(copy, {recursive: true, force: true});
    }
});

describe("build", () => {
    let copy: string;

    beforeAll(() => {
        copy = copyProject();
        runNode(copy, tsup);
    }, 120_000);

    it("should emit javascript and declarations for every source file, in both formats", () => {
        const sources = fs.readdirSync(path.join(copy, "src"), {recursive: true, encoding: "utf8"})
            .filter((file) => file.endsWith(".ts"));
        expect(sources).toContain("index.ts");
        const expected = sources.flatMap((file) =>
            [".js", ".mjs", ".d.ts", ".d.mts"].map((extension) => file.replace(/\.ts$/, extension)));
        expect(expected.filter((file) => !fs.existsSync(path.join(copy, "dist", file)))).toEqual([]);
    });

    it("should emit the entry points that package.json names", () => {
        const manifest = JSON.parse(fs.readFileSync(path.join(copy, "package.json"), "utf8"));
        for (const entry of [manifest.main, manifest.module, manifest.types]) {
            expect(fs.existsSync(path.join(copy, entry)), entry).toBe(true);
        }
    });

    it("should export the same names from the sources, both formats and both declarations", () => {
        const [source, cjsTypes, esmTypes] = exportsOf(
            path.join(copy, "src", "index.ts"),
            path.join(copy, "dist", "index.d.ts"),
            path.join(copy, "dist", "index.d.mts"),
        );
        expect(source.values).toContain("createShare");
        expect(source.names.length).toBeGreaterThan(source.values.length);
        expect(cjsTypes).toEqual(source);
        expect(esmTypes).toEqual(source);

        const loaded = JSON.parse(runNode(copy, "-e", `
            import("./dist/index.mjs").then((esm) => {
                const cjs = require("./dist/index.js");
                console.log(JSON.stringify({cjs: Object.keys(cjs).sort(), esm: Object.keys(esm).sort()}));
            });
        `));
        expect(loaded).toEqual({cjs: source.values, esm: source.values});
    }, 60_000);

    it("should emit declarations that type check a consumer", () => {
        // a class exported only as a type, or a declaration that became 'any', fails here.
        const consumer = (entry: string) => `
            import {PRIVATE_SHARE_MODE, PROXY_BACKEND_MODE, Root, Share, ShareRequest, createShare} from "${entry}";
            export const share = (root: Root): Promise<Share> =>
                createShare(root, new ShareRequest(PRIVATE_SHARE_MODE, PROXY_BACKEND_MODE, "http://localhost"));
            // @ts-expect-error a share mode has to be one of the declared modes.
            new ShareRequest(42, PROXY_BACKEND_MODE, "http://localhost");
        `;
        const files = [path.join(copy, "consumer.cts"), path.join(copy, "consumer.mts")];
        fs.writeFileSync(files[0], consumer("./dist/index.js"));
        fs.writeFileSync(files[1], consumer("./dist/index.mjs"));
        const diagnostics = ts.getPreEmitDiagnostics(ts.createProgram(files, compilerOptions));
        expect(diagnostics.map((d) => ts.flattenDiagnosticMessageText(d.messageText, "\n"))).toEqual([]);
    }, 60_000);
});

// runs tsup's command line, and exits when its stdin closes. a vitest worker that dies never
// reaches its cleanup, and a watcher it had started would otherwise run on.
const watchScript = `
    process.stdin.on("close", () => process.exit()).resume();
    require(${JSON.stringify(tsup)});
`;

describe("build watch", () => {
    let watcher: ChildProcess | undefined;

    afterAll(async () => {
        if (watcher !== undefined && watcher.exitCode === null && watcher.signalCode === null) {
            const exited = new Promise((resolve) => watcher!.once("exit", resolve));
            watcher.kill("SIGKILL");
            await exited;
        }
    });

    it("should rebuild javascript and declarations after an edit", async () => {
        const copy = copyProject();
        const outputs = ["status.js", "status.d.ts", "status.d.mts"].map((name) => path.join(copy, "dist", "zrok", name));
        const read = (file: string) => fs.existsSync(file) ? fs.readFileSync(file, "utf8") : "";
        // the module's code can move to a shared chunk, so look for it in any of them.
        const esm = () => fs.readdirSync(path.join(copy, "dist"), {recursive: true, encoding: "utf8"})
            .filter((name) => name.endsWith(".mjs")).map((name) => read(path.join(copy, "dist", name))).join("\n");

        fs.writeFileSync(path.join(copy, "watch.cjs"), watchScript);
        let log = "";
        watcher = spawn(process.execPath, ["watch.cjs", "--watch"], {cwd: copy, env: childEnv(copy), stdio: "pipe"});
        watcher.stdout!.on("data", (data) => log += data);
        watcher.stderr!.on("data", (data) => log += data);
        const until = (condition: () => boolean) =>
            vi.waitUntil(condition, {timeout: 60_000, interval: 100}).catch(() => {
                throw new Error("timed out waiting for the watcher, which printed:\n" + log);
            });
        await until(() => log.includes("Watching for changes") && outputs.every((file) => read(file) !== ""));

        // tsup does not say when its watchers are ready, so the edit is repeated until it is seen.
        const source = path.join(copy, "src", "zrok", "status.ts");
        const original = fs.readFileSync(source, "utf8");
        let polls = 0;
        await until(() => {
            if (polls++ % 100 === 0) {
                fs.writeFileSync(source, original + `\nexport const watchProbe: number = ${polls};\n`);
            }
            return [...outputs.map(read), esm()].every((text) => text.includes("watchProbe"));
        });
    }, 200_000);
});
