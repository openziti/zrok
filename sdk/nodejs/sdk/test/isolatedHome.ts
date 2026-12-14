// the sdk keeps its environment in ~/.zrok2 and finds it through os.homedir(), so
// a test that enables, saves or deletes an environment writes wherever the home
// directory is. this setup file, registered in vitest.config.ts, gives every test
// file its own disposable home: os.homedir() answers with a temporary directory
// created for that file on first use, and removed when the file finishes. a file
// whose tests are all skipped never creates one.
//
// tests and fixtures that touch the filesystem call isolatedHome() first. it
// throws unless the sdk's own path resolution lands inside the disposable home,
// so a broken or bypassed redirection fails the test before anything is written.

import {afterAll, vi} from "vitest";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import {rootDir} from "../src/zrok/paths";

type HomeState = {home: string; finished: boolean; create: () => string};

// the state lives on globalThis rather than in this module, because with --no-isolate
// the mocked os module is created once per worker and outlives this file's first run.
// a test file that calls vi.resetModules() evaluates this module a second time; that
// evaluation joins the file's unfinished state instead of starting another home.
const isolation = vi.hoisted(() => {
    const key = Symbol.for("zrok2.sdk.test.isolatedHome");
    const state = (): HomeState => {
        const current = (globalThis as any)[key] as HomeState | undefined;
        if (current === undefined) {
            throw new Error("os.homedir() called before the isolated test home was set up");
        }
        return current;
    };
    const homedir = (): string => {
        const current = state();
        if (current.finished) {
            throw new Error("os.homedir() called after the isolated test home was removed");
        }
        if (current.home === "") {
            current.home = current.create();
        }
        return current.home;
    };
    const redirect = async (importOriginal: () => Promise<typeof import("node:os")>) => {
        const actual = await importOriginal();
        return {...actual, homedir, default: {...actual, homedir}};
    };
    const begin = (create: () => string): void => {
        const current = (globalThis as any)[key] as HomeState | undefined;
        if (current === undefined || current.finished) {
            (globalThis as any)[key] = {home: "", finished: false, create};
        }
    };
    return {state, homedir, redirect, begin};
});

vi.mock("os", (importOriginal) => isolation.redirect(importOriginal as () => Promise<typeof import("node:os")>));
vi.mock("node:os", (importOriginal) => isolation.redirect(importOriginal as () => Promise<typeof import("node:os")>));

isolation.begin(() => fs.mkdtempSync(path.join(os.tmpdir(), "zrok2-sdk-home-")));

export const isolatedHome = (): string => {
    const home = isolation.homedir();
    if (!fs.existsSync(home)) {
        throw new Error("isolated test home '" + home + "' is missing");
    }
    const expected = path.join(home, ".zrok2");
    if (rootDir() !== expected) {
        throw new Error("sdk root resolves to '" + rootDir() + "', not the isolated test home '" + expected + "'");
    }
    return home;
};

// registered once per evaluation; the first to run removes the home, the rest find it finished.
afterAll(() => {
    const current = isolation.state();
    if (current.finished) {
        return;
    }
    current.finished = true;
    if (current.home !== "") {
        fs.rmSync(current.home, {recursive: true, force: true});
    }
});
