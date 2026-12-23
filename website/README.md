# Website

This website is built using [Docusaurus](https://docusaurus.io/), a modern static website generator.

### Installation

```
$ yarn
```

### Local Development

```
$ yarn start
```

This command starts a local development server and opens up a browser window. Most changes are reflected live without having to restart the server.

### Build

```
$ yarn build
```

This command generates static content into the `build` directory and can be served using any static contents hosting service.


### Checking the diagrams

```
$ yarn build
$ yarn check:diagrams
```

This opens the pages with Mermaid diagrams from the production build in headless Chromium, and compares each rendered diagram with its source in the docs. It needs Node 20.11 or newer and a Chromium or Chrome on the `PATH`, or its location in `CHROMIUM`. Add `--screenshots <dir>` to keep a capture of each diagram. Run it after changing a diagram or updating Mermaid. A page with a new diagram has to be added to the list in `scripts/check-diagrams.mjs`.

Docusaurus accepts any Mermaid from 11.6.0 up. Mermaid 13 installs on the site's Node 20, so without a guard a regenerated lockfile or `yarn upgrade` would move the site to a new Mermaid major with no error. A resolution keeps it on Mermaid 11; see [Resolutions](#resolutions).

### Checking keyboard navigation and search

```
$ yarn build
$ yarn check:navigation
```

This opens a docs page from the production build in headless Chromium, at a desktop and a narrow size, with the same requirements as the diagram check. It presses Tab with the page's scripts blocked and again after hydration, and expects a focus ring each time, including after a click in the text; a mouse click must leave no ring. It then opens the search, enters a query and closes it, with every Algolia request answered by a local fixture, so nothing reaches Algolia. The search keeps its query in the page's address, so the check also expects the query to appear in the address and clear on close, and opens a page whose address carries a query. Run it after updating Docusaurus or the NetFoundry theme, after changing focus styles in `src/css/custom.css`, or after a lockfile change that moves `qs`, which reads and writes that address.

### Checking generated content

```
$ yarn build
$ yarn check:content
```

This opens the production build in headless Chromium, with the same requirements as the diagram check, and checks what the build generates from the docs rather than copying them. Every image the build processed must declare the width and height of its file. The YAML examples included from files, such as the Ansible example on the Linux installation pages, must show the same text before and after hydration and carry every entry of the source file. Each SVG embedded in the stylesheet must decode and draw. The licence of js-yaml, which the build publishes at `/licenses/js-yaml/LICENSE.txt`, must match the installed package's, so the check needs `node_modules`. Run it after updating Docusaurus, the image, YAML, CSS or SVG tooling, or after changing the YAML examples. The check finds a further page that renders one of the YAML files it lists, and fails until the page is listed too. A page that renders a new YAML file is not found that way, and has to be added to the list in `scripts/check-content.mjs` by hand.

### Resolutions

`package.json` holds three packages below the newest release their dependents accept. All three are `resolutions`, so `yarn upgrade` and a regenerated lockfile keep them.

- **`ai` 5.0.222**, for the NetFoundry theme. Later 5.0 releases depend on `undici` 5, which has unfixed advisories. The site installs `ai` for the theme but does not bundle it. Remove the resolution when the theme no longer depends on `ai` 5, or when an `ai` release in the theme's range no longer depends on a vulnerable `undici`. Yarn reports `ai`'s `zod` peer as unmet because of the resolution. `zod` is installed beside `ai` and satisfies it.
- **`image-size` 2.1.0**, for Docusaurus's MDX loader. Later releases need Node 22, and the site builds on Node 20. Remove the resolution when the site builds on Node 22 or later.
- **`mermaid` `^11.17.2`**, for `@docusaurus/theme-mermaid`, which accepts any release from 11.6.0. It keeps diagrams on the Mermaid 11 line and lets Yarn take later 11.x releases. Mermaid 12 changes diagram layout and colours and needs Node 22.12. Mermaid 13 splits Mermaid into separate packages and has not been tried with the site. Remove the resolution when the site moves to a newer Mermaid major on purpose, after `yarn check:diagrams` and a comparison of the rendered diagrams, or when the theme's own range excludes the majors the site has not adopted.

### Licences

js-yaml reaches the browser through `src/components/cat-yaml.jsx`, and its current releases carry no licence comment for the minifier to keep. A small plugin in `docusaurus.config.ts` copies the licence of the installed js-yaml to `/licenses/js-yaml/LICENSE.txt` in the build, and `yarn check:content` checks it.

### Cutting a new doc version

New doc releases should only be cut when major revisions are coming and the current version is ready to be frozen. Cutting a new version will snapshot the current ./docs directory and copy it all into the ./website/versioned_docs directory based on the version that is tagged.

```
$ yarn docusaurus docs:version 1.1`
```

The default doc version that is displayed is managed in the `docusaurus.config.js` file. By default the last version that was cut will be displayed, but this can be overridden be updating the config to render the "current" doc version.

```
  presets: [
    [
        docs: {
          // These lines to show the current docs by default and assign them a label
          lastVersion: 'current',
          versions: {
             current: {
               label: '1.0',
             },
          },

        },
```

### Deployment

Using SSH:

```
$ USE_SSH=true yarn deploy
```

Not using SSH:

```
$ GIT_USER=<Your GitHub username> yarn deploy
```

If you are using GitHub pages for hosting, this command is a convenient way to build the website and push to the `gh-pages` branch.
