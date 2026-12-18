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

Docusaurus accepts any Mermaid from 11.6.0 up, so only `yarn.lock` keeps the site on Mermaid 11. Regenerating the lockfile, or running `yarn upgrade`, selects Mermaid 12, which needs Node 22.12 and draws diagrams differently.

### Checking keyboard navigation and search

```
$ yarn build
$ yarn check:navigation
```

This opens a docs page from the production build in headless Chromium, at a desktop and a narrow size, with the same requirements as the diagram check. It presses Tab with the page's scripts blocked and again after hydration, and expects a focus ring each time, including after a click in the text; a mouse click must leave no ring. It then opens the search, enters a query and closes it, with every Algolia request answered by a local fixture, so nothing reaches Algolia. Run it after updating Docusaurus or the NetFoundry theme, or after changing focus styles in `src/css/custom.css`.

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
