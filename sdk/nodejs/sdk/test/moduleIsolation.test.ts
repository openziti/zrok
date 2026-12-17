// runs the other suites again in a second vitest, all in one worker with --no-isolate, where
// a file inherits whatever the files before it left loaded. the mocks have to hold whichever
// file comes first, so the suites run in path order and then in the reverse of it: between
// them, every file runs both before and after every other. the ordinary run cannot show a
// mock that leaks or is bypassed, because it gives each file a worker of its own.

import {describe, expect, it} from "vitest";
import {execFile} from "node:child_process";
import * as fs from "node:fs";
import * as path from "node:path";
import {isolatedHome} from "./isolatedHome";

// build.test.ts loads no sdk modules, and takes too long to repeat.
const excluded = ["build.test.ts", path.basename(__filename)];
const suites = fs.readdirSync(__dirname, {recursive: true, encoding: "utf8"})
    .filter((file) => file.endsWith(".test.ts") && !excluded.includes(file))
    .map((file) => path.join(__dirname, file).replaceAll("\\", "/"))
    .sort();

// uses the project's own vitest.config.ts, and changes only the workers, the order and the reports.
// the default reporter is there for failures: the json report leaves out unhandled errors.
const script = `
    const {files, report} = JSON.parse(process.argv[1]);
    import("vitest/node").then(async ({BaseSequencer, startVitest}) => {
        class Sequencer extends BaseSequencer {
            async sort(specs) {
                return [...specs].sort((a, b) => files.indexOf(a.moduleId) - files.indexOf(b.moduleId));
            }
        }
        const vitest = await startVitest("test", files, {
            watch: false, isolate: false, minWorkers: 1, maxWorkers: 1,
            sequence: {sequencer: Sequencer}, reporters: ["default", "json"], outputFile: {json: report},
        });
        await vitest.close();
    });
`;

// without a controller in its environment, the child skips the integration tests. their files
// still load the real sdk modules, which is what the mocked suites have to withstand.
const childEnv = (): NodeJS.ProcessEnv => {
    const env: NodeJS.ProcessEnv = {...process.env, HOME: isolatedHome(), USERPROFILE: isolatedHome()};
    for (const name of ["ZROK2_API_ENDPOINT", "ZROK2_ADMIN_TOKEN", "ZROK_API_ENDPOINT"]) {
        delete env[name];
    }
    return env;
};

// the integration suites, whose tests the child skips. it has to run every other test.
const isIntegration = (file: string): boolean => path.basename(path.dirname(file)) === "integration";

type Report = {
    success: boolean;
    testResults: {
        name: string;
        startTime: number;
        message: string;
        assertionResults: {fullName: string; status: string; failureMessages: string[]}[];
    }[];
};

const failuresIn = (report: Report): string[] => report.testResults.flatMap((file) => [
    ...(file.message !== "" ? [file.name + ": " + file.message] : []),
    ...file.assertionResults.filter((test) => test.status === "failed")
        .map((test) => file.name + " > " + test.fullName + ": " + test.failureMessages.join("\n")),
]);

// returns the report of a run that succeeded. anything else throws: a child that failed,
// was killed or timed out, even after a good report, and a missing or failing report.
const runInOneWorker = async (files: string[]): Promise<Report> => {
    const reportFile = path.join(isolatedHome(), "report.json");
    fs.rmSync(reportFile, {force: true});
    const child = await new Promise<{error: any; stdout: string; stderr: string}>((resolve) => {
        execFile(process.execPath, ["-e", script, JSON.stringify({files, report: reportFile})],
            {cwd: path.resolve(__dirname, ".."), env: childEnv(), timeout: 110_000},
            (error, stdout, stderr) => resolve({error, stdout, stderr}));
    });

    let report: Report | undefined;
    let unreadable = "";
    try {
        report = JSON.parse(fs.readFileSync(reportFile, "utf8"));
    } catch (err) {
        unreadable = String(err);
    }
    if (child.error !== null || report?.success !== true) {
        const {error} = child;
        throw new Error([
            "the child vitest did not succeed",
            "exit: " + (error === null ? "0" : `code '${error.code}', signal '${error.signal}', killed '${error.killed}'`),
            "report: " + (report === undefined ? unreadable : `success '${report.success}'`),
            ...(report === undefined ? [] : failuresIn(report)),
            "stdout:", child.stdout,
            "stderr:", child.stderr,
        ].join("\n"));
    }
    return report;
};

describe.sequential("suites that share a worker", () => {
    it.each([
        ["path order", suites],
        ["reverse path order", [...suites].reverse()],
    ])("should pass in %s", async (_, files) => {
        const {testResults} = await runInOneWorker(files);

        expect(testResults.map((file) => file.name).sort()).toEqual(suites);

        // a run that skipped the mocked suites would prove nothing.
        expect(testResults.filter((file) => file.assertionResults.length === 0).map((file) => file.name)).toEqual([]);
        expect(testResults.flatMap((file) => file.assertionResults
            .filter((test) => test.status !== (isIntegration(file.name) ? "skipped" : "passed"))
            .map((test) => file.name + " > " + test.fullName + ": " + test.status))).toEqual([]);

        // the order is the point of the test, so check that vitest kept to it. the skipped
        // integration tests never start, so they have no start time to compare.
        const byStart = testResults.filter((file) => !isIntegration(file.name))
            .sort((a, b) => a.startTime - b.startTime).map((file) => file.name);
        expect(byStart).toEqual(files.filter((file) => !isIntegration(file)));
    }, 120_000);
});
