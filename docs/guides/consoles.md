# The consoles

Sibyl has two consoles for managing the host. Both use the System API, so a change in one shows in the other.

- The `sibyl` TUI is a terminal interface. You run it on the host, at the console or over SSH.
- The web console is a set of pages in the browser at `https://<address>:8443/console/`. You can use it from a laptop or a phone without SSH.

Neither console shows the System API key, a client key after its first display, or a provider key. Chat is not part of either console. Use Open WebUI at `https://<address>/` for chat.

## The sibyl TUI

Run `sibyl` on the host. The TUI has seven screens.

| Key | Action |
|---|---|
| `1` to `7` | Go to that screen |
| `tab`, `shift+tab` | Go to the next or the previous screen |
| `q` | Quit |
| `ctrl+c` | Quit, also while a form is open |

The bottom of each screen shows its actions as buttons, such as `[n] new client`. Press the key, or click the button. The buttons stay at the bottom on a small screen, and the screen above them scrolls.

- Click a tab to open it. Click a list row to select it, and click it again to open it, as `enter` does.
- The mouse wheel, `PgUp` and `PgDn` scroll the screen. A line at the bottom of the screen says when there is more.
- While a form is open, `enter` goes to the next field, `shift+tab` goes back, and `esc` discards the form. A click on a field moves to it. A click on an option of a list picks it, a click on a yes or no button sets it, and a click on the `←` or `→` of an inline list moves it. A click never submits a form. In a settings form, `ctrl+s` saves from any field. The model settings form shows one section at a time, with a bar of all the sections above it. `pgup` and `pgdn` go to the previous or the next section, and a click on a name goes to that section. A dot marks a section with a change. A form that deletes, erases a disk or asks you to confirm has no `ctrl+s`: answer its last field.
- A drag selects text, and the release copies it to the clipboard. The selection stays highlighted until the next key or click. A click without a drag clicks, as before.
- The copy uses OSC 52, a terminal escape code. In iTerm2, turn on Settings > General > Selection > "Applications in terminal may access clipboard". The macOS Terminal does not support OSC 52. There, hold `fn` while you drag, so that the terminal itself selects the text. In iTerm2, `option` with a drag does the same.
- A new client key on Router and the recovery key of a new pool on Host show only once. Each has a line of its own. Drag over the key, or press `y`, to copy it. `esc` hides it.

### Screens and keys

| Key | Screen | Keys on the screen |
|---|---|---|
| `1` | Status | `r` restarts the selected service. `o` connects Open WebUI with an admin key. `u` checks for an update. `U` applies it. `B` reboots into a staged update. |
| `2` | Hardware | `e` changes the GPUs, the backend and the default layout. |
| `3` | Models | The list shows each model with its size and whether it is loaded, each drafter and adapter under the model that uses it, and the unused drafters and adapters last. The details show the context, the settings, the drafter and the benchmark. `enter` edits the settings. `v` installs a missing vision companion. `l` loads the model, or unloads it when it is loaded. `f` finds a drafter. `A` finds a LoRA adapter. `b` benchmarks the backends. `o` starts the optimizer, or cancels it. `a` applies the optimizer's settings. `d` deletes the model. |
| `4` | Download | `/` searches Hugging Face. `t` sets a Hugging Face token. `x` cancels a download. `R` retries one. |
| `5` | Host | `h` hostname. `n` network. `t` joins or leaves a tailnet. `a` adds an operator. `p` makes a model pool. `x` detaches a pool. For a selected operator, `s` changes the SSH keys and `d` deletes the operator. After a network change, `c` keeps the change. |
| `6` | Router | Five sections: Clients, Providers, Profiles, Calibration and Activity. `←` and `→` change the section. Clients: `n` new client, `e` edit, `K` new key, `d` delete. Providers: `n` add, `e` change, `d` delete. Profiles: `n` new profile, `e` edit the selected profile or rule, `a` add a rule, `<` and `>` move a rule, `d` delete, `s` sensitive words and classifier. Calibration: `e` settings, `l` loads the model that the samples wait for, `a` applies a proposal, `C` deletes the samples. |
| `7` | Stacks | Each model stack with a bar of the memory on each GPU, its members and the chat context. `n` new stack, `e` edit, `l` load every member, `d` delete. An edit shows the new fit first: `enter` saves and applies it, `e` edits again, and `esc` discards it. A stack that does not fit has no `enter`. |

Use `↑` and `↓` to select a row in a list.

The Status screen shows the addresses, the GPU memory and the state of each service. The Router screen shows the spend per client and the last decisions. [Use the router](router.md) explains each Router key.

The other guides explain the work on each screen:

- Models and downloads: [Models](models.md).
- Hostname, network, operators and pools: [Host](host.md).
- Updates: [Updates](updates.md).

### The setup wizard

`sibyl setup` starts the TUI as a wizard. The wizard goes through the setup steps in order, and each step opens the normal screen for it. Press `]` for the next step and `[` to go back. You can run `sibyl setup` again at any time. [First boot](../getting-started/first-boot.md) describes each step.

## The web console

Open `https://<address>:8443/console/` in a browser. If your computer does not trust the Sibyl certificate authority, the browser shows a certificate warning. [First boot](../getting-started/first-boot.md) explains how to trust it.

### Sign in

1. Open `https://<address>:8443/console/`.
2. Type the user name and the password of a host account in the `wheel` group. The admin account from the install is one.
3. Select Sign in.

The console opens on the Router page.

If the user or the password is wrong, the page says "Wrong user or password. The user must be in the wheel group." The message is the same when the account does not exist.

Sign-in has these limits:

- After 5 failed sign-ins from one address in a minute, that address must wait a minute.
- After 10 failed sign-ins for one account in 10 minutes, the host refuses that account until those failures are 10 minutes old. SSH and the TUI still work in that time.
- An account whose expiry date has passed cannot sign in.

### Sessions

A session ends after 12 hours, or after 1 hour without use. A page that refreshes itself does not count as use, so a page left open still ends after 1 hour. A restart of the System API ends every session.

To end a session yourself, select Sign out.

If a network change gives the host a new address, open the console at the new address and sign in again. The session cookie belongs to the old address.

### Pages

| Page | What you can do |
|---|---|
| Router | Clients and keys, providers, profiles and rules, calibration settings, sensitive words and the classifier, calibration results and proposals, and the last decisions. See [Use the router](router.md). |
| Models | See the installed models. Edit a model's settings, run the benchmark or the optimizer, or delete a model. See [Models](models.md). |
| Stacks | See each model stack with the memory on each GPU. Make or edit a stack, check its fit before you save it, load it, or delete it. Upload and delete reference clips. See [Run a model stack](models.md#run-a-model-stack). |
| Downloads | Search Hugging Face, start a download, cancel or retry one, and set or remove the Hugging Face token. See [Models](models.md). |
| Hardware | Select the GPUs, the backend and the default layout. |
| Host | Change the hostname and the network, join or leave a tailnet, add or delete operators and their SSH keys, and make or detach model pools. See [Host](host.md). |
| Status | See the services, restart one, connect Open WebUI, check for an update, apply it, and reboot. See [Updates](updates.md). |
| Setup | See the six steps of `sibyl setup` in the same order. Each step shows whether it is done and links to its page. |

The live parts of a page, such as download progress and the router's last decisions, refresh every 5 seconds.

A delete, a reboot, a disk erase and a new client key sit behind a collapsed section, so each takes two clicks. The second button names the thing that changes, such as "Delete rule secrets". Making a model pool also asks you to type the disk's serial number.

[Web console design](../design/web-console.md) explains how the console works.
