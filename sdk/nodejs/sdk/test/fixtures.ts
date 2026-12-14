import {vi} from "vitest";
import {Root, Metadata, Environment, Config} from "../src/zrok/environment";
import {Configuration} from "../src/api";
import {rootDir} from "../src/zrok/paths";
import {isolatedHome} from "./isolatedHome";
import * as fs from "node:fs";

export const mockRoot = (opts?: {
    token?: string;
    zId?: string;
    apiEndpoint?: string;
    config?: Config;
}): Root => {
    let env = new Environment(
        opts?.token || "test-token",
        opts?.zId || "test-zid",
        opts?.apiEndpoint || "https://test.zrok.io",
    );
    let metadata = new Metadata("v0.4", isolatedRootDir());
    let root = new Root(metadata, env, opts?.config);

    // mock client() to skip the version check
    root.client = vi.fn().mockResolvedValue(
        new Configuration({
            basePath: env.apiEndpoint + "/api/v2",
            apiKey: env.accountToken,
        })
    );

    return root;
}

export const disabledRoot = (): Root => {
    let metadata = new Metadata("v0.4", isolatedRootDir());
    let root = new Root(metadata, undefined);
    return root;
}

// the .zrok2 directory the sdk resolves, after checking that it lies inside this
// test file's disposable home.
export const isolatedRootDir = (): string => {
    isolatedHome();
    return rootDir();
}

// removes the sdk root inside this test file's disposable home, so a test that
// writes environment files starts from an absent root.
export const resetIsolatedRoot = (): void => {
    fs.rmSync(isolatedRootDir(), {recursive: true, force: true});
}
