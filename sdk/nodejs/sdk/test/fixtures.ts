import {vi} from "vitest";
import {Root, Metadata, Environment, Config} from "../src/zrok/environment";
import {Configuration} from "../src/api";
import {rootDir} from "../src/zrok/paths";
import {isolatedHome} from "./isolatedHome";
import * as fs from "node:fs";

// the default api endpoint is under .invalid, which never resolves, so a call that gets
// past a test's mocks fails instead of reaching a real host.
export const mockRoot = (opts?: {
    token?: string;
    zId?: string;
    apiEndpoint?: string;
    config?: Config;
}): Root => {
    let env = new Environment(
        opts?.token || "test-token",
        opts?.zId || "test-zid",
        opts?.apiEndpoint || "https://zrok.invalid",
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

// the arguments of every call made so far to one method of an api class that the test file
// mocks with vi.mock("../src/api"). it shows that the mock handled a call whose result
// says nothing about where the call went.
export const apiCalls = (api: unknown, method: string): any[][] =>
    vi.mocked(api as any).mock.results.flatMap((result: any) => result.value[method]?.mock.calls ?? []);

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
