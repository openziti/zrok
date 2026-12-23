import {Root, Metadata, Environment, Config} from "../../src/zrok/environment";
import {enable, disable} from "../../src/zrok/enable";
import {AdminApi, Configuration} from "../../src/api";
import {metadataFile, identitiesDir, rootDir} from "../../src/zrok/paths";
import {isolatedHome} from "../isolatedHome";
import {randomBytes} from "node:crypto";
import * as fs from "node:fs";
import * as os from "node:os";

export const getEndpoint = (): string | undefined => {
    return process.env.ZROK2_API_ENDPOINT;
}

export const getAdminToken = (): string | undefined => {
    return process.env.ZROK2_ADMIN_TOKEN;
}

export const shouldSkip = (): boolean => {
    return !getEndpoint() || !getAdminToken();
}

// the account's email follows the scenario account convention, 'scenario-<label>@zrok.internal', which the
// integration workflow's controller inventory counts as a retained test account
// (docker/compose/zrok2-instance/dangerous.docker.test.bash). the suites run in parallel workers, so the label is
// random rather than a timestamp, which two suites can share.
export const createTestAccount = async (endpoint: string, adminToken: string): Promise<string> => {
    let cfg = new Configuration({
        basePath: endpoint + "/api/v2",
        apiKey: adminToken,
    });
    let adminApi = new AdminApi(cfg);
    let res = await adminApi.createAccount({
        body: {
            email: `scenario-node-sdk-${randomBytes(8).toString("hex")}@zrok.internal`,
            password: `test-password-${Date.now()}`,
        },
    });
    return res.accountToken!;
}

// enables an environment in this test file's disposable home (test/isolatedHome.ts).
// the fixture claims the home's .zrok2 directory by creating it, and fails if it
// already exists, so a second root in the same home is refused rather than
// overwriting the first one's environment and identity.
export const createEnabledRoot = async (endpoint: string, accountToken: string): Promise<Root> => {
    isolatedHome();
    let dir = rootDir();
    fs.mkdirSync(dir);

    let root = new Root(new Metadata("v0.4", dir), undefined, new Config(endpoint));
    try {
        // write metadata file so rootExists() returns true
        fs.writeFileSync(metadataFile(), JSON.stringify({v: "v0.4"}));
        await enable(root, accountToken, "integration test", os.hostname());
    } catch (err) {
        releaseRoot(root);
        throw err;
    }
    return root;
}

// disables the environment, then removes the files the fixture and enable() wrote.
// anything else in the directory is left where it is, along with the directories
// holding it; the disposable home is removed when the test file finishes.
export const cleanupRoot = async (root: Root): Promise<void> => {
    try {
        await disable(root);
    } catch {
        // ignore disable errors
    }
    releaseRoot(root);
}

const releaseRoot = (root: Root): void => {
    isolatedHome();
    if (root.metadata.rootPath !== rootDir()) {
        throw new Error("refusing to clean up '" + root.metadata.rootPath + "', which this fixture did not create");
    }
    root.deleteEnvironment();
    fs.rmSync(metadataFile(), {force: true});
    removeIfEmpty(identitiesDir());
    removeIfEmpty(rootDir());
}

const removeIfEmpty = (dir: string): void => {
    if (fs.existsSync(dir) && fs.readdirSync(dir).length === 0) {
        fs.rmdirSync(dir);
    }
}
