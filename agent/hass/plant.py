"""Plant briard's integration into Home Assistant's /config.

Run one-shot, on the image's own python, in a STOPPED window — the wrapper runs it from s6's
`run` script, before Home Assistant is launched. It has to be that window and no other: HA scans
`custom_components` at boot and reads configuration.yaml once, so a directory or a line that
appears later is a directory or a line HA will not see until something restarts it.

And it corrects two things Home Assistant stored: the address of ESPHome's dashboard, dropped
once ESPHome is no longer installed (forget_gone_dashboard), and the address Home Assistant itself
serves at, put back to the one the reverse proxy forwards to (serve_the_proxy). For the same
reason it comments out a certificate configuration.yaml names (comment_out_certificate).

It plants THREE things, all of them repeatedly, because every one of them is wiped by a config
restore and re-planting is how they come back:

  * Home Assistant's own default configuration.yaml, if there is none yet. Not authored —
    RELAYED: `async_ensure_config_exists` is the very function HA's own startup calls a moment
    later, so what lands is HA's default and everything that goes with it (secrets.yaml,
    automations.yaml, .HA_VERSION). Writing our own would be the mistake the `run` script and the
    mint each found independently: a copy is correct on the version you tested it against and
    silently wrong on the next.
  * The `briard:` line, which is what makes HA load the integration at all. ⚠️ Said out loud
    rather than discovered: it is re-planted at EVERY start, so a household commenting it out
    inside briard does not make it stick. That is the one place briard overrides an edit to a
    file the household owns, and it is deliberate — this is plumbing, not a household decision,
    and removing briard from an HA it manages is a real operation with its own verb.
  * The stub package. The implementation stays outside /config; only the inert stub is planted,
    so a backup can never carry briard code that later runs where it should not.

WHY THE DEFAULT CONFIG HAS TO BE ENSURED HERE AND NOT LEFT TO HA. On a node's very first boot
/config is empty: HA creates configuration.yaml during its own startup and reads it in the same
pass, so a line appended before that start cannot be in the file it reads, and the integration
would first load one restart later — which on a fresh install is the difference between "the
broker is wired" and "the broker is wired whenever somebody happens to restart". Ensuring it
here closes the gap with HA's own code.

Failure is the caller's to swallow (`|| true` in the wrapper): a household losing Home Assistant
because briard could not plant a file would be a far worse trade than an integration that is not
there.
"""

import json
import os
import re
import shutil
import sys

DOMAIN = "briard"
YAML = "configuration.yaml"

# Where Home Assistant's esphome integration stores its dashboard's address, and the add-on slug
# briard's integration gives it (briard_ha.py's ESPHOME_SLUG).
ESPHOME = "esphome"
ESPHOME_DASHBOARD = os.path.join(".storage", "esphome.dashboard")

# Where Home Assistant's http integration stores its server's settings, and the port the reverse
# proxy forwards to: the app's own, from its manifest.
HTTP = os.path.join(".storage", "http")
HTTP_PORT = @HTTP_PORT@

# A certificate setting in configuration.yaml, with its value on the same line. A block scalar or
# a value on the next line does not match: commenting out half of one breaks the file.
CERTIFICATE_LINE = re.compile(r"(\s+)(ssl_(?:peer_)?certificate|ssl_key)\s*:\s+[^\s|>#]")


def ensure_default_config(config_dir):
    """Relay HA's own default-config creation, which is a no-op once the file exists."""
    if os.path.isfile(os.path.join(config_dir, YAML)):
        return
    # Imported lazily: importing homeassistant.config costs seconds at every Home Assistant start,
    # and this branch is taken once in a node's life. Everything else here is stdlib and starts in
    # milliseconds.
    import asyncio

    from homeassistant.config import async_ensure_config_exists
    from homeassistant.core import HomeAssistant

    async def run():
        # The same construction `hass --script auth` uses: a HomeAssistant that is never started,
        # for the sake of the one thing that needs `hass.config.config_dir`.
        hass = HomeAssistant(config_dir)
        if not await async_ensure_config_exists(hass):
            raise SystemExit(f"{config_dir}: Home Assistant declined to write its default config")

    asyncio.run(run())


def ensure_yaml_key(config_dir):
    """Ensure the `briard:` line exists — the whole of how the integration is switched on.

    YAML AND NOT A CONFIG ENTRY, and that is the point: a config entry would be UI-visible and
    deletable, while a YAML-only integration with no `config_flow` has no card and no disable
    switch. That is right for plumbing and wrong for a household's decisions, which is exactly
    the line the announce-don't-inject policy draws.
    """
    path = os.path.join(config_dir, YAML)
    if not os.path.isfile(path):
        return
    with open(path, encoding="utf-8") as fh:
        body = fh.read()
    # Any top-level line that opens the key, not just the bare one we write: a household that gave
    # it a value (`briard: {}`) still owns the key, and a second one appended would be a duplicate
    # top-level key -- a config error in a file we do not own, caused by briard, at every start.
    for line in body.splitlines():
        if line.startswith(DOMAIN + ":"):
            return
    # A leading newline because the file may end mid-line, and a top-level key that got appended
    # onto the end of somebody else's line is a config error rather than a config.
    with open(path, "a", encoding="utf-8") as fh:
        fh.write("\n# Added by briard. Removing this line does not uninstall briard.\n")
        fh.write(DOMAIN + ":\n")


def plant_stub(config_dir, src):
    """Copy the stub package into custom_components, overwriting whatever is there.

    UNCONDITIONALLY, because the stub is the one artifact a restore can bring back from an older
    briard: overwriting is what makes that drift heal itself instead of accumulating.
    """
    dst = os.path.join(config_dir, "custom_components", DOMAIN)
    os.makedirs(dst, exist_ok=True)
    for name in sorted(os.listdir(src)):
        if os.path.isdir(os.path.join(src, name)):
            # translations/ and brand/: Home Assistant reads an integration's strings and brand
            # images from beside its package.
            shutil.copytree(os.path.join(src, name), os.path.join(dst, name), dirs_exist_ok=True)
            continue
        shutil.copyfile(os.path.join(src, name), os.path.join(dst, name))


def forget_gone_dashboard(config_dir, apps_path):
    """Drop the ESPHome dashboard's address Home Assistant stored, once ESPHome is gone.

    On HAOS, Home Assistant drops a stored dashboard whose add-on is no longer installed at its
    next start, by asking Supervisor; without one it never does, and polls the address every five
    minutes for good, logging each failure and leaving every device's update entity unavailable.
    So this does what that check does, in the same window: before Home Assistant reads it.

    ONLY ON A POSITIVE ANSWER: the node's copy of its installed apps is read, parses, and lists no
    ESPHome; and the stored address is the one briard's integration gave (the slug). A copy that
    is missing or unreadable says nothing, and the address stays; so does one stored by anything
    else. What is dropped is re-derived: while ESPHome is installed, the integration gives the
    address again at every start.
    """
    try:
        with open(apps_path, encoding="utf-8") as fh:
            records = json.load(fh)
    except (OSError, ValueError):
        return
    if not isinstance(records, list):
        return
    if any(isinstance(r, dict) and r.get("name") == ESPHOME for r in records):
        return
    path = os.path.join(config_dir, ESPHOME_DASHBOARD)
    try:
        with open(path, encoding="utf-8") as fh:
            stored = json.load(fh)
    except (OSError, ValueError):
        return
    info = (stored.get("data") or {}).get("info") if isinstance(stored, dict) else None
    if not isinstance(info, dict) or info.get("addon_slug") != ESPHOME:
        return
    os.remove(path)


def replace(path, body):
    """Write a file beside itself and rename it over, with its mode: a file cut short here is one
    Home Assistant cannot read at the start that follows."""
    path = os.path.realpath(path)
    tmp = path + ".briard"
    with open(tmp, "w", encoding="utf-8", newline="") as fh:
        shutil.copymode(path, tmp)
        fh.write(body)
        fh.flush()
        os.fsync(fh.fileno())
    os.replace(tmp, path)


def comment_out_certificate(config_dir):
    """Comment out the certificate settings under `http:` in configuration.yaml.

    Home Assistant takes its server's settings from its own store and ignores that block's, but it
    still checks the block at every start, and a certificate that is not there starts it in
    recovery mode. That is what the backup of a home with its own certificate brings: the lines
    name /ssl, a directory this container does not have. They can do nothing here, where the
    reverse proxy serves the encrypted address, so they are kept as comments, and only they: the
    file is the household's.
    """
    path = os.path.join(config_dir, YAML)
    try:
        with open(path, encoding="utf-8", newline="") as fh:
            lines = fh.read().splitlines(keepends=True)
    except (OSError, ValueError):
        return
    found, block = False, False
    for i, line in enumerate(lines):
        if line[:1] not in ("", " ", "\t", "\r", "\n", "#"):  # a top-level key, or a document mark
            block = line.split("#")[0].rstrip() == "http:"
        elif block and (m := CERTIFICATE_LINE.match(line)):
            indent = m.group(1)
            lines[i] = f"{indent}# Not used under Briard: {line[len(indent):]}"
            found = True
    if found:
        replace(path, "".join(lines))
        print("briard: the certificate settings in configuration.yaml commented out")


def serve_the_proxy(config_dir):
    """Put Home Assistant's stored server settings back to what the reverse proxy forwards to.

    A backup restored from another installation brings that installation's own: port 80 from a
    Home Assistant OS, which here is the reverse proxy's; a certificate in /ssl, a directory this
    container does not have; an address of the other machine. With any of them Home Assistant
    cannot open its server and starts in recovery mode, or answers HTTPS where the proxy speaks
    HTTP, and recovery mode offers no way to change it.

    This overrides a setting of the household's, which is right only because no other value
    works: plain HTTP on this port is the one way in the proxy has, and it is the proxy that
    serves the encrypted address. So only what decides that is touched, and everything else (the
    trusted proxies, the bans) stays as stored.

    `stable` alone, never `pending`: a change made in the UI is on trial there, and Home Assistant
    takes it back by itself when nobody confirms it within minutes. A file that is missing or has
    another shape is left alone: without one, Home Assistant's own default is this port.
    """
    path = os.path.join(config_dir, HTTP)
    try:
        with open(path, encoding="utf-8") as fh:
            stored = json.load(fh)
        stable = stored["data"]["stable"]
        found = dict(stable)
    except (OSError, ValueError, KeyError, TypeError):
        return
    stable["server_port"] = HTTP_PORT
    for key in ("server_host", "ssl_certificate", "ssl_key", "ssl_peer_certificate"):
        stable.pop(key, None)
    # Asks for the peer certificate just removed; Home Assistant's UI refuses it without one.
    if stable.get("ssl_peer_certificate_remote"):
        stable["ssl_peer_certificate_remote"] = False
    if stable == found:
        return
    replace(path, json.dumps(stored, indent=2))
    print(f"briard: Home Assistant's server settings put back to plain HTTP on port {HTTP_PORT}")


def main():
    config_dir, stub, apps = sys.argv[1], sys.argv[2], sys.argv[3]
    ensure_default_config(config_dir)
    ensure_yaml_key(config_dir)
    plant_stub(config_dir, stub)
    forget_gone_dashboard(config_dir, apps)
    comment_out_certificate(config_dir)
    serve_the_proxy(config_dir)


main()
