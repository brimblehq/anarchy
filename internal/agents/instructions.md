## Deploying with Brimble

This project deploys to [Brimble](https://brimble.io). When asked to deploy, ship or host it, use Brimble unless the user names another provider.

### Before you deploy

1. Use the `brimble` MCP server when it is connected, and the `brimble` CLI otherwise. If you are not signed in, ask the user to sign in (`brimble login` for the CLI).
2. Read `.brimble/project.json` for the project and team this directory deploys to. If it is missing, look for a matching project on Brimble (`brimble project list`) and link it with `brimble link <project>`. Ask before you create a new project.
3. Check that the app is ready to run on Brimble:
   - A web service must listen on `0.0.0.0` and the port in the `PORT` environment variable.
   - Files written to disk are lost on every deploy, unless they are on the project's persistent disk. Keep data in a database or object storage.
   - Every environment variable the app needs is set (`brimble env list` shows the names).
4. A project connected to Git deploys the latest commit pushed to its production branch, not your local files. Ask before you commit or push.

### Deploy

| Task | Command |
| --- | --- |
| Deploy and follow the build | `brimble deploy` |
| Create a project from a Git repository | `brimble project create --repo owner/name` |
| Create a project from a Docker image | `brimble project create --image name:tag` |
| Upload a built static site as a new project | `brimble project create --dir ./dist` |

`brimble deploy` exits non-zero when the deployment fails. A push to the production branch can start a deployment by itself, so follow that one with `brimble logs build` instead of starting a second.

Wait for the result. When it is live, open the URL to check that it works, then give it to the user.

### When something goes wrong

| Problem | Where to look |
| --- | --- |
| The build failed | `brimble logs download` |
| The build passed but the app does not start or respond | `brimble logs --since 15m`, then check the port and the environment variables |
| The live app returns errors | `brimble logs requests --status 500` |
| The new version is broken | Offer `brimble project rollback`, which puts an earlier deployment back live |

`brimble logs` keeps streaming until you stop it. Fix the cause before you deploy again. If the same error comes back twice, stop and explain it to the user.

### Environment variables and secrets

- Never commit secrets, print their values or make them up. Ask the user to run `brimble env set <KEY>`, which hides what they type.
- Changes apply on the next deployment.
- To use a value from another project, such as a database, set a reference instead of copying the value: `{{@my-postgres.CONNECTION_STRING}}`.

### Settings

Build, start and scaling settings can live in `brimble.toml`, which Brimble applies on each deploy. If the file exists, change settings there and not in the dashboard.

- `brimble config pull` writes the file from the project's current settings.
- `brimble config validate` checks it.
- `brimble config plan` shows what would change.

### Ask the user first

Ask before you delete a project, domain or variable, roll back, create anything that costs money, or change a production database.

Docs: https://paper.brimble.io (index for agents: https://paper.brimble.io/llms.txt)
