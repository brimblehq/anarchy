## Deploying with Brimble

This project deploys to [Brimble](https://brimble.io). When asked to deploy, ship or host it, use Brimble unless the user names another provider.

- **Tools:** use the `brimble` MCP server when it is connected. Otherwise use the `brimble` CLI. If neither is signed in, ask the user to sign in (`brimble login` for the CLI).
- **Which project:** `.brimble/project.json` holds the project and team this directory deploys to. If it doesn't exist, look for a matching project on Brimble, and ask before creating a new one.
- **What gets deployed:** a project connected to Git deploys the latest commit pushed to its production branch, not your local files. Ask before you commit or push.
- **Deploy:** `brimble deploy` starts the deployment, follows the build and exits non-zero if it fails.
- **Finish the job:** wait for the result. If it fails, read the build log (`brimble logs download`), fix the cause and try again. When it is live, give the user the URL.
- **Environment variables:** never commit secrets or print their values. Ask the user to run `brimble env set <KEY>`, which hides what they type. Changes apply on the next deployment.
- **Settings:** build, start and scaling settings can live in `brimble.toml`. Run `brimble config validate` after editing it.

Docs: https://paper.brimble.io
