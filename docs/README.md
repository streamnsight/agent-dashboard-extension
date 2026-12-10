<!--
Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.
-->

# Agent Dashboard landing page

## Preview locally

From the repository root, serve `docs/` at the same subpath GitHub Pages uses.

```sh
preview_dir=$(mktemp -d)
ln -s "$PWD/docs" "$preview_dir/agent-dashboard-extension"
python3 -m http.server 8000 --bind 127.0.0.1 --directory "$preview_dir"
```

Open <http://127.0.0.1:8000/agent-dashboard-extension/>. Check the Features, Demo, and Install links at desktop and mobile widths. Use Ctrl+C to stop the server.

## Publish on GitHub Pages

1. After the repository becomes public, confirm that `main` contains `docs/index.html` and its assets.
2. In the GitHub repository, open **Settings → Pages**. Under **Build and deployment**, choose **Deploy from a branch**.
3. Select branch **main** and folder **/docs**, then click **Save**.
4. After deployment succeeds, click **Visit site** in Pages settings. The default project URL is <https://streamnsight.github.io/agent-dashboard-extension/>. Check the repository link and confirm that GitHub Releases lists the VSIX assets.

The page is served as static files. Keep site assets inside `docs/` and use paths relative to `index.html`, such as `./styles.css`.

[GitHub Pages publishing source documentation](https://docs.github.com/en/pages/getting-started-with-github-pages/configuring-a-publishing-source-for-your-github-pages-site)

## Add the demo video

Replace the `demo-frame` placeholder inside the `#demo` section in `index.html` with the captioned video. For a video hosted with the site, store it under `docs/` and use a relative URL.
