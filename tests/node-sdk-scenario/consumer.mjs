// a consumer of the packed Node SDK, run by packed-consumer.bash from a clean project outside the SDK tree, where
// '@openziti/zrok2' is the installed tarball. it uses the package's public API alone: it enables an environment in
// its HOME with the account token it is given, loads and initializes the native OpenZiti binding, creates a public
// share in the public namespace and serves the response it is given through express(share). it prints
//
//   consumer: node <version>, @openziti/zrok2 <version>
//   consumer: ready '<endpoint>'
//
// once it is listening. on SIGINT it releases the share, requires that the environment no longer lists it, disables
// the environment and prints 'consumer: released' before it exits 0. any failure exits 1, after releasing what it
// can. it never prints the account token.
//
// environment: HOME (holding .zrok2/metadata.json), ZROK2_API_ENDPOINT, ZROK2_CONSUMER_ACCOUNT_TOKEN and
// ZROK2_CONSUMER_RESPONSE.

import {createRequire} from "node:module";
import * as os from "node:os";
import {
    createShare,
    deleteShare,
    disable,
    enable,
    express,
    init,
    listShares,
    loadRoot,
    PROXY_BACKEND_MODE,
    PUBLIC_SHARE_MODE,
    setLogLevel,
    ShareRequest,
} from "@openziti/zrok2";

const token = process.env.ZROK2_CONSUMER_ACCOUNT_TOKEN || "";
const response = process.env.ZROK2_CONSUMER_RESPONSE || "";

let root;
let shr;
let stopping = false;

// error messages from the SDK can quote a request; the account token is removed from anything printed
const say = (line) => console.log("consumer: " + (token ? line.split(token).join("[redacted]") : line));

const release = async () => {
    let failed = false;
    if (shr) {
        try {
            await deleteShare(root, shr);
            const listed = await listShares(root);
            if (listed.some((s) => s.token === shr.shareToken)) {
                say(`the environment still lists share '${shr.shareToken}' after its release`);
                failed = true;
            }
            shr = undefined;
        } catch (err) {
            say(`unable to release the share: ${err}`);
            failed = true;
        }
    }
    if (root && root.isEnabled()) {
        try {
            await disable(root);
        } catch (err) {
            say(`unable to disable the environment: ${err}`);
            failed = true;
        }
    }
    return !failed;
};

const fail = async (what, err) => {
    say(`${what}: ${err}`);
    if (!stopping) {
        stopping = true;
        await release();
    }
    process.exit(1);
};

const main = async () => {
    if (!token || !response) {
        return fail("configuration", "ZROK2_CONSUMER_ACCOUNT_TOKEN and ZROK2_CONSUMER_RESPONSE must both be set");
    }
    const installed = createRequire(import.meta.url)("@openziti/zrok2/package.json").version;
    say(`node ${process.version}, @openziti/zrok2 ${installed}`);

    root = loadRoot();
    if (root.isEnabled()) {
        return fail("environment", "the home already holds an enabled environment");
    }
    await enable(root, token, "zrok2 node sdk packed consumer", os.hostname());
    if (!root.isEnabled()) {
        return fail("environment", "enable returned without enabling the environment");
    }

    setLogLevel(0);
    await init(root);

    shr = await createShare(root, new ShareRequest(PUBLIC_SHARE_MODE, PROXY_BACKEND_MODE, "zrok2-node-sdk-consumer"));
    const endpoints = shr.frontendEndpoints || [];
    if (endpoints.length !== 1) {
        return fail("share", `expected one frontend endpoint, got ${endpoints.length}`);
    }

    process.on("SIGINT", async () => {
        if (stopping) {
            return;
        }
        stopping = true;
        if (await release()) {
            say("released");
            process.exit(0);
        }
        process.exit(1);
    });

    const app = express(shr);
    app.get("/", (_req, res) => {
        res.type("text/plain").send(response);
    });
    app.listen(undefined, () => say(`ready '${endpoints[0]}'`));
};

main().catch((err) => fail("unexpected failure", err));
