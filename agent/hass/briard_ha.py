"""briard's Home Assistant integration — the implementation, mounted outside /config.

WHY ANY CODE INSIDE HOME ASSISTANT AT ALL. Everything briard does to HA from outside runs in the
stopped window the s6 `run` wrapper provides, and talks HTTP to a process it is already inside
of. That is the right shape for exactly one thing — the token, which has to exist at t=0 with no
return channel — and the wrong shape for everything else. In here there is no waiting for HA to
serve, no token to exchange and no flow API: `hass` is in hand.

THE CONTROL TOKEN'S MINT STAYS OUTSIDE, deliberately. An integration can only mint once HA is
up and loaded, so that value would arrive late and have to be pushed back out to the guest
agent — the return channel the stopped-window mint exists to avoid. This side needs no
credential to act, and the token goes on serving the consumers OUTSIDE HA (the readiness gate).
The one thing minted IN here is the other way round: the household's own LOGIN (`LoginView`),
asked for over HTTP by a caller that is already holding the control token and waiting for the
answer — no return channel, and a live auth manager, which is the thing no outside call has.

FAILURE IS CONTAINED BY HOME ASSISTANT ITSELF, which is what makes code in here affordable on a
fleet: a component's setup runs inside `(CancelledError, SystemExit, Exception)`, so HA logs a
setup error and keeps booting. Briard's features degrade; the household never loses Home
Assistant. Everything below holds itself to the same bar one level down — a step that fails is
logged and dropped, never raised at setup.
"""

import asyncio
from datetime import timedelta
from http import HTTPStatus
import json
import logging
import socket
from urllib.parse import quote

from homeassistant.auth.providers import homeassistant as auth_ha
from homeassistant.components import zeroconf as ha_zeroconf
from homeassistant.components.auth import create_auth_code
from homeassistant.components.http import KEY_HASS, KEY_HASS_USER, HomeAssistantView
from homeassistant.components.update import UpdateEntity, UpdateEntityFeature
from homeassistant.config_entries import SOURCE_HASSIO, SOURCE_USER
from homeassistant.core import CoreState
from homeassistant.data_entry_flow import FlowResultType
from homeassistant.helpers import issue_registry as ir
from homeassistant.helpers.discovery import async_load_platform
from homeassistant.helpers.event import async_track_time_interval
from homeassistant.helpers.service_info.hassio import HassioServiceInfo
from homeassistant.helpers.start import async_at_started
from homeassistant.helpers.storage import Store
from zeroconf.asyncio import AsyncServiceInfo

_LOGGER = logging.getLogger(__name__)

DOMAIN = "briard"

# Where PhoneView keeps the password: Home Assistant's own storage, written the way its auth
# store is (private, atomic).
PHONE_STORE = "briard.phone"

class LoginView(HomeAssistantView):
    """POST /api/briard/login — an auth code that logs a browser in as Home Assistant's OWNER.

    THE ONE THING THIS INTEGRATION MINTS, and why it may: the household
    dashboard has already authenticated the browser — a trusted device, by proof of access to the
    `briard` CLI — so handing it a login to the Home Assistant it owns is delegated auth, not a
    bypass. The shape is HA's own onboarding's: `create_auth_code` is what the user step calls,
    and the code exchanges at /auth/token like any other, bound to the client_id given here.

    ALWAYS THE OWNER, NEVER ANOTHER USER. HA's `is_owner` flag, not ours: stateless, and as true
    of an adopted or restored HA as of one we set up. With no owner — the flag is deletable — this
    REFUSES and says so; it never picks an admin instead, which would be asserting an identity
    nobody authenticated.

    Behind HA's own auth and gated on admin. The caller is the node's control channel, whose
    system user is admin; that token already drives the whole HA API, so nothing here widens it.
    """

    url = "/api/briard/login"
    name = "api:briard:login"
    requires_auth = True

    async def post(self, request):
        """Mint a code for the owner, bound to the caller's client_id."""
        if not request[KEY_HASS_USER].is_admin:
            return self.json_message("admin only", HTTPStatus.FORBIDDEN)
        try:
            body = await request.json()
        except ValueError:
            return self.json_message("invalid JSON", HTTPStatus.BAD_REQUEST)
        client_id = body.get("client_id") if isinstance(body, dict) else None
        if not isinstance(client_id, str) or not client_id:
            return self.json_message("client_id required", HTTPStatus.BAD_REQUEST)
        hass = request.app[KEY_HASS]
        owner = await hass.auth.async_get_owner()
        if owner is None:
            return self.json_message("Home Assistant has no owner account", HTTPStatus.CONFLICT, "no_owner")
        credential = next(iter(owner.credentials), None)
        if credential is None:
            return self.json_message("the owner has no credential to log in with", HTTPStatus.CONFLICT, "no_credential")
        return self.json({"auth_code": create_auth_code(hass, client_id, credential)})

class PhoneView(HomeAssistantView):
    """GET/POST /api/briard/phone — what the companion app signs in with: the owner's username and
    the password kept for it.

    WHY A PASSWORD IS KEPT AT ALL. The companion app signs in only on Home Assistant's own login
    page, so a code minted here (LoginView) cannot reach it, and Home Assistant keeps a bcrypt hash
    nobody can read back. So the password the dashboard sets is kept, here, in Home Assistant's
    own storage beside the auth store: a restore, an undo, a backup and a failover carry them
    together, and an uninstall takes both. It exposes nothing new: the auth store beside it holds
    every refresh token in the clear.

    GET answers the username, and the kept password while it still signs the owner in, checked
    with the provider's own check; otherwise the password is "" (the household changed it, or
    nothing was ever kept). It changes nothing. POST sets the given password on the owner and keeps
    it; like Home Assistant's own admin_change_password it revokes no session, so every browser and
    phone already signed in stays so.

    The owner and only the owner, behind HA's auth and gated on admin, exactly like LoginView.
    """

    url = "/api/briard/phone"
    name = "api:briard:phone"
    requires_auth = True

    def __init__(self, store):
        self._store = store
        # One change at a time: two interleaved could keep one password and set the other.
        self._lock = asyncio.Lock()

    async def get(self, request):
        """The owner's username, and the kept password while it signs in."""
        if not request[KEY_HASS_USER].is_admin:
            return self.json_message("admin only", HTTPStatus.FORBIDDEN)
        provider, username, refusal = await self._owner(request)
        if refusal is not None:
            return refusal
        kept = (await self._store.async_load() or {}).get("password")
        password = ""
        if isinstance(kept, str) and kept:
            try:
                await provider.async_validate_login(username, kept)
                password = kept
            except auth_ha.InvalidAuth:
                pass
        return self.json({"username": username, "password": password})

    async def post(self, request):
        """Set the given password on the owner's login, and keep it."""
        if not request[KEY_HASS_USER].is_admin:
            return self.json_message("admin only", HTTPStatus.FORBIDDEN)
        try:
            body = await request.json()
        except ValueError:
            return self.json_message("invalid JSON", HTTPStatus.BAD_REQUEST)
        password = body.get("password") if isinstance(body, dict) else None
        if not isinstance(password, str) or len(password) < 8:
            return self.json_message("password required (8+ characters)", HTTPStatus.BAD_REQUEST)
        provider, username, refusal = await self._owner(request)
        if refusal is not None:
            return refusal
        async with self._lock:
            await provider.async_change_password(username, password)
            await self._store.async_save({"password": password})
        return self.json({"username": username})

    async def _owner(self, request):
        """The password provider and the owner's username on it, or the refusal to answer."""
        hass = request.app[KEY_HASS]
        owner = await hass.auth.async_get_owner()
        if owner is None:
            return None, None, self.json_message("Home Assistant has no owner account", HTTPStatus.CONFLICT, "no_owner")
        provider = auth_ha.async_get_provider(hass)
        username = provider.async_get_username(owner)
        if username is None:
            return None, None, self.json_message("the owner has no password login", HTTPStatus.CONFLICT, "no_credential")
        return provider, username, None

class QuiesceView(HomeAssistantView):
    """POST /api/briard/quiesce — hold the recorder still while the node takes a ring member.

    WHY THIS IS HOME ASSISTANT'S JOB. The node snapshots /config's subvolume while Home
    Assistant is RUNNING for its clock sample, and the recorder's SQLite database is the one part
    of it a snapshot can catch mid-write. Home Assistant already has the mechanism its own backups
    use — a truncating WAL checkpoint and a held `BEGIN IMMEDIATE` — and it runs on the recorder's
    OWN task queue, so the recorder stops writing and buffers rather than colliding with an outside
    connection holding the same lock.

    `{"hold": true}` locks; `{"hold": false}` unlocks and answers `{"held": …}`, which is Home
    Assistant's own verdict on whether the lock survived the window. It breaks its own lock if the
    buffered backlog grows too far while locked (logging that the backup cannot be trusted), so a
    false `held` is the node's signal to label that member crash-consistent after all.

    ⚠️ `lock_database` IS AN INTERNAL API, and accepting that is deliberate: it is what Home
    Assistant's own backup depends on, so it cannot quietly stop existing, and every failure here
    is an error status the node answers by taking the member unquiesced and SAYING so. It never
    fails the snapshot, and it can never fail Home Assistant.

    Behind HA's own auth and gated on admin, exactly like LoginView above: the caller is the node's
    control channel, whose system user is admin.
    """

    url = "/api/briard/quiesce"
    name = "api:briard:quiesce"
    requires_auth = True

    async def post(self, request):
        """Lock or unlock the recorder database."""
        if not request[KEY_HASS_USER].is_admin:
            return self.json_message("admin only", HTTPStatus.FORBIDDEN)
        try:
            body = await request.json()
        except ValueError:
            return self.json_message("invalid JSON", HTTPStatus.BAD_REQUEST)
        if not isinstance(body, dict) or not isinstance(body.get("hold"), bool):
            return self.json_message("hold must be a boolean", HTTPStatus.BAD_REQUEST)
        hass = request.app[KEY_HASS]
        # Imported here, not at module scope: a Home Assistant with the recorder disabled has no
        # such module, and this integration must still load for everything else it does.
        try:
            from homeassistant.components.recorder import get_instance
        except ImportError:
            return self.json_message("this Home Assistant has no recorder", HTTPStatus.NOT_IMPLEMENTED)
        try:
            recorder = get_instance(hass)
        except (KeyError, RuntimeError) as err:  # the recorder is not set up on this instance
            return self.json_message(f"no recorder: {err}", HTTPStatus.NOT_IMPLEMENTED)
        if body["hold"]:
            # Raises TimeoutError after its own 30s if the lock cannot be taken, and returns False
            # if one is already held -- which for us means an earlier window was never released, so
            # say so rather than snapshot behind somebody else's lock.
            try:
                locked = await recorder.lock_database()
            except (TimeoutError, AttributeError) as err:
                # AttributeError is the rename this file is braced for. Both end the same way, and
                # the node's fallback is a member labelled crash-consistent.
                _LOGGER.warning("briard: could not lock the recorder database: %s", err)
                return self.json_message(f"could not lock: {err}", HTTPStatus.SERVICE_UNAVAILABLE)
            if not locked:
                return self.json_message("the recorder database is already locked", HTTPStatus.CONFLICT)
            return self.json({"held": True})
        try:
            held = recorder.unlock_database()
        except AttributeError as err:
            _LOGGER.warning("briard: could not unlock the recorder database: %s", err)
            return self.json_message(f"could not unlock: {err}", HTTPStatus.SERVICE_UNAVAILABLE)
        # False here is not an error: Home Assistant resumed writing because the window ran long,
        # and the member is simply crash-consistent. The node decides what that means.
        return self.json({"held": bool(held)})

# The event the node fires on Home Assistant's bus when something outside it changed that this
# integration may act on — today, a broker installed next to an HA already running. The contract,
# whose other half is agent/hass/nudge.go, is that the event carries nothing: it means
# "reconsider", and everything below re-derives its world from scratch, so a lost, duplicated or
# unrelated one all cost the same.
EVENT_RECONSIDER = "briard_reconsider"

# The broker briard installs, as Home Assistant reaches it: every app shares the guest's
# network namespace or publishes into it, so the address is loopback and the config is anonymous.
# The node substitutes the port from the other app's package, which owns it; a second copy here
# would be a second thing to keep in step with the catalog.
BROKER_HOST = "127.0.0.1"
BROKER_PORT = @MQTT_PORT@

# ESPHome's dashboard, as Home Assistant reaches it: its trusted site, on the guest's loopback,
# whose port the node substitutes from ESPHome's package as it does the broker's.
ESPHOME_HOST = "127.0.0.1"
ESPHOME_PORT = @ESPHOME_PORT@

async def async_setup(hass, config):
    """Set up briard from its `briard:` line in configuration.yaml."""

    # One at a time: the two ways in — the start below and a nudge from the node — can land
    # together, which without this lock is two flows racing the same empty slot. HA's
    # `single_config_entry: true` would refuse the second, so the cost is a confusing log line
    # rather than a duplicate entry; a lock is cheaper than explaining that.
    running = asyncio.Lock()

    async def _reconsider():
        async with running:
            try:
                await _wire_mqtt(hass)
            except Exception:  # noqa: BLE001 — nothing in here may cost a household its Home Assistant
                _LOGGER.warning("briard: could not offer the node's MQTT broker", exc_info=True)
            try:
                await _wire_esphome(hass)
            except Exception:  # noqa: BLE001 — the same
                _LOGGER.warning("briard: could not tell Home Assistant where ESPHome is", exc_info=True)

    async def _started(_hass):
        await _reconsider()

    async def _nudged(_event):
        # Only once HA is fully up. A nudge mid-boot is not lost work: `_started` below has not run
        # yet and will, against a settled Home Assistant; acting now would start a config flow into
        # a boot still setting entries up, for no gain. `hass.is_running` is deliberately not the
        # test — it is true during `starting` too.
        if hass.state is not CoreState.running:
            _LOGGER.debug("briard: nudged during startup; the start hook will do this")
            return
        await _reconsider()

    # The login minter and the companion app's sign-in, from the moment HA serves: they need
    # nothing loaded but the auth manager.
    hass.http.register_view(LoginView())
    hass.http.register_view(PhoneView(Store(hass, 1, PHONE_STORE, private=True, atomic_writes=True)))
    # And the recorder hold, for the same reason: it resolves the recorder per request, so it is
    # correct from the moment HA serves and stays correct if the recorder is reloaded under it.
    hass.http.register_view(QuiesceView())

    # Started, not set-up: config entries are loaded by then, so "does an mqtt entry exist" has a
    # truthful answer, and starting a flow is not competing with the rest of the boot.
    async_at_started(hass, _started)
    # And the same work on demand, for whatever changes outside Home Assistant while it runs. The
    # listener is never removed: this integration lives as long as the process, and `async_setup`
    # has no unload counterpart to remove it in.
    hass.bus.async_listen(EVENT_RECONSIDER, _nudged)

    # What needs attention on the node, mirrored into Repairs: at start, then on a slow poll of the copy.
    async def _mirror(_now=None):
        try:
            await _mirror_alerts(hass)
        except Exception:  # noqa: BLE001 — nothing in here may cost a household its Home Assistant
            _LOGGER.warning("briard: could not mirror the node's alerts into Repairs", exc_info=True)

    async_at_started(hass, _mirror)
    async_track_time_interval(hass, _mirror, ALERTS_EVERY)

    # The household's casa name as Home Assistant's external URL, and that URL in its mDNS record:
    # at start, then on the same slow poll, because the name is usually confirmed while Home
    # Assistant is already running.
    async def _external(_now=None):
        try:
            await _offer_external_url(hass)
            await _announce_external_url(hass)
        except Exception:  # noqa: BLE001 — nothing in here may cost a household its Home Assistant
            _LOGGER.warning("briard: could not set or announce Home Assistant's external URL", exc_info=True)

    async_at_started(hass, _external)
    async_track_time_interval(hass, _external, EXTERNAL_URL_EVERY)

    # The apps' updates, as update entities (below). A platform is loaded, not set up here: Home
    # Assistant sets the update integration up first, then calls the stub's update.py.
    hass.async_create_task(async_load_platform(hass, "update", DOMAIN, {}, config))
    return True

# The node's alerts as Repairs issues. The host agent keeps the one record of every alert; the
# guest holds a copy, bound read-only into this container at ALERTS_PATH. Repairs shows what needs
# attention by the rule of the dashboard tile and the tray count: the latest record of each key
# that is an open condition or an event, at warning or above, not dismissed on the dashboard. Each
# is one issue; a record that stops needing attention -- resolved, dismissed, or replaced by the
# key's next record -- deletes its issue. Nothing here acts: the issues are not fixable, "Learn
# more" leads to the Briard dashboard, the one place to act, and Ignore hides an issue in Home
# Assistant only -- this container has no way to tell Briard anything.
#
# An issue is a record, not a key (its id is the key and the record's time), as a dismissal is: an
# Ignore holds for that record, and the key's next one -- the event again, the condition reopened
# or changed -- is a new issue. Not persistent: Home Assistant drops them at a restart (keeping an
# Ignore) and this rebuilds them from the copy at start, so an issue never outlives its copy.
#
# A copy that is absent or unreadable changes nothing, in either direction. Unknown is not "all
# clear": the copy is missing before the host's first push and on a host too old to push one.
ALERTS_PATH = "@ALERTS_PATH@"
DASHBOARD_URL = "@DASHBOARD_URL@"
ALERTS_EVERY = timedelta(seconds=30)

# Severity is the node's word for loudness; only warning and critical ask for attention.
_SEVERITY = {
    "critical": ir.IssueSeverity.CRITICAL,
    "warning": ir.IssueSeverity.WARNING,
}

def _attention():
    """What needs attention, by issue id -- the latest record per key, where that is an open
    condition or an event at warning or above and not dismissed -- or None when there is no copy
    to read. The node's own rule (notify.Attention), read the same way. Blocking; called in the
    executor."""
    try:
        with open(ALERTS_PATH, encoding="utf-8") as fh:
            records = json.load(fh)
    except (OSError, ValueError):
        return None
    if not isinstance(records, list):
        return None
    latest = {}
    for rec in records:
        if isinstance(rec, dict) and isinstance(rec.get("key"), str):
            latest[rec["key"]] = rec
    return {
        f"{key}@{rec.get('at', '')}": rec
        for key, rec in latest.items()
        if rec.get("kind") in ("open", "event") and rec.get("severity") in _SEVERITY and not rec.get("dismissed")
    }

async def _mirror_alerts(hass):
    """Make Briard's issues exactly what the copy says needs attention."""
    now = await hass.async_add_executor_job(_attention)
    if now is None:
        return
    for issue_id, rec in now.items():
        # Create-or-replace; Home Assistant writes and announces only a change.
        ir.async_create_issue(
            hass,
            DOMAIN,
            issue_id,
            is_fixable=False,
            is_persistent=False,
            severity=_SEVERITY[rec["severity"]],
            learn_more_url=DASHBOARD_URL + "#alert-" + quote(rec["key"], safe=":-"),
            translation_key="alert",
            translation_placeholders={"title": str(rec.get("title", "")), "body": str(rec.get("body", ""))},
        )
    registry = ir.async_get(hass)
    for domain, issue_id in list(registry.issues):
        if domain == DOMAIN and issue_id not in now:
            ir.async_delete_issue(hass, DOMAIN, issue_id)

# The apps' updates as update entities. The node offers an app's update when the catalog names a
# release it does not run, and never takes one unasked; the guest writes each installed app's
# running and latest version to APPS_PATH, beside the alert copy. One update entity per app, so an
# offer shows where Home Assistant shows every update, under Settings. Nothing here acts: the
# entity cannot install (Home Assistant has no door to the node, and this adds none), and its
# release link leads to the app's page on the Briard dashboard, the one place to take the update.
# Skip is Home Assistant's own and stays on its side. The latest version is the node's words for
# the offer, the page's: `2026.12.2`, or `2026.12.1 · Matter update` when the version stays and
# something under it moved. Home Assistant reads two equal strings as no update before it asks
# which is newer, and anything the node offers is newer, so the entity answers yes whenever it is
# asked. A household that skipped one Matter update is not told of a second here, whose words are
# the same; the page still offers it.
#
# A copy that is absent or unreadable changes nothing, as with the alerts; an app the copy no
# longer lists is unavailable rather than removed, since nothing here can tell why it went.
APPS_PATH = "@APPS_PATH@"
APPS_EVERY = timedelta(seconds=30)

def _releases():
    """The copy's apps by name, or None when there is no copy to read. Blocking; called in the
    executor."""
    try:
        with open(APPS_PATH, encoding="utf-8") as fh:
            records = json.load(fh)
    except (OSError, ValueError):
        return None
    if not isinstance(records, list):
        return None
    return {r["name"]: r for r in records if isinstance(r, dict) and isinstance(r.get("name"), str)}

class AppUpdate(UpdateEntity):
    """One installed app's update, as the node offers it."""

    _attr_should_poll = False
    _attr_supported_features = UpdateEntityFeature(0)

    def __init__(self, name):
        self._app = name
        self._attr_unique_id = f"{DOMAIN}_{name}"
        self.entity_id = f"update.{DOMAIN}_{name.replace('-', '_')}"
        self._attr_release_url = DASHBOARD_URL + "apps/" + quote(name)

    def version_is_newer(self, latest_version, installed_version):
        """What the node offers is newer than what it runs: asked only when the two differ, and the
        words for an update under the same version are no version to compare."""
        return True

    def take(self, rec):
        """Take one record of the copy, or None when the copy no longer lists the app."""
        if rec is None:
            self._attr_available = False
        else:
            title = str(rec.get("title") or self._app)
            self._attr_available = True
            self._attr_name = title
            self._attr_title = title
            self._attr_installed_version = str(rec.get("running") or "") or None
            self._attr_latest_version = str(rec.get("latest") or "") or None
            self._attr_release_summary = (
                f"Update {title} from the Briard dashboard. Briard checks that it starts and works "
                "afterwards and puts it back by itself if not; you can also undo the update "
                "later from its History."
            )
        if self.hass is not None:
            self.async_write_ha_state()

async def async_setup_update_platform(hass, async_add_entities):
    """The update platform, handed over by the stub: an entity per app the copy lists, kept to
    the copy on the alerts' slow poll."""
    entities = {}

    async def _refresh(_now=None):
        try:
            recs = await hass.async_add_executor_job(_releases)
            if recs is None:
                return
            new = []
            for name, rec in recs.items():
                if name not in entities:
                    entities[name] = AppUpdate(name)
                    new.append(entities[name])
            for name, entity in entities.items():
                entity.take(recs.get(name))
            if new:
                async_add_entities(new)
        except Exception:  # noqa: BLE001 — nothing in here may cost a household its Home Assistant
            _LOGGER.warning("briard: could not read the apps' updates", exc_info=True)

    await _refresh()
    async_track_time_interval(hass, _refresh, APPS_EVERY)

# The casa name as Home Assistant's external URL. Without one Home Assistant cannot cast a
# dashboard to a Chromecast or Nest Hub, which needs https, and the casa name has a real
# certificate. The node writes the URL to EXTERNAL_URL_PATH only once the household's own network
# has been seen to resolve that name and its certificate is in place, and empties it otherwise, so
# nothing here decides whether the name works.
#
# Fill an empty slot, never anything else. An external URL already set (Nabu Casa, DuckDNS, the
# household's own domain, or ours from an earlier start) is left alone, and this never clears one:
# a name that later stops resolving costs a cast, while the internal URL stays their way in. A
# core config managed in YAML is skipped too: `async_update` would mark it UI-managed, and YAML
# owns those keys. Live, with no restart: `async_update` is what Settings -> System -> Network
# calls. Compared against the string, because ConfigSource is a StrEnum whose module has moved
# between releases.
EXTERNAL_URL_PATH = "@EXTERNAL_URL_PATH@"
EXTERNAL_URL_EVERY = timedelta(seconds=30)

def _read_external_url():
    """The URL the node offers, or "" when it offers none. Blocking; called in the executor."""
    try:
        with open(EXTERNAL_URL_PATH, encoding="utf-8") as fh:
            return fh.read().strip()
    except OSError:
        return ""

async def _offer_external_url(hass):
    """Set the offered URL as Home Assistant's external URL, if it has none."""
    if hass.config.external_url or hass.config.config_source == "yaml":
        return
    url = await hass.async_add_executor_job(_read_external_url)
    if not url.startswith("https://"):
        return
    await hass.config.async_update(external_url=url)
    _LOGGER.info("briard: set Home Assistant's external URL to %s", url)

# Home Assistant's own mDNS record carries its URLs, and the companion app's discovery hands a
# phone the record's base_url. Home Assistant builds the record once, at boot, before this
# integration loads, and never again, so a URL set while it runs, ours or the household's, would
# reach phones only after a restart. On each poll a record whose external URL is not the one set
# is replaced, with the same name, host, addresses and port, carrying what Home Assistant itself
# would announce at its next start: a set external URL is both external_url and base_url.
# Compared on the poll rather than done once when the URL is set, because Home Assistant
# registers the record a moment after its frontend loads and the first poll may come first.
# Only where Home Assistant runs its zeroconf at all (asking for the instance otherwise would
# start one), and never for a URL longer than a TXT value holds, which Home Assistant would
# announce as "".
HA_ZEROCONF_TYPE = "_home-assistant._tcp.local."
TXT_VALUE_MAX = 255

async def _announce_external_url(hass):
    """Make Home Assistant's own mDNS record carry its external URL."""
    url = hass.config.external_url
    if not url or len(url.encode()) > TXT_VALUE_MAX or ha_zeroconf.DOMAIN not in hass.config.components:
        return
    aio_zc = await ha_zeroconf.async_get_async_instance(hass)
    for info in aio_zc.zeroconf.registry.async_get_infos_type(HA_ZEROCONF_TYPE):
        properties = dict(info.decoded_properties)
        if properties.get("external_url") == url:
            continue
        properties["external_url"] = properties["base_url"] = url
        await aio_zc.async_update_service(AsyncServiceInfo(
            info.type,
            info.name,
            port=info.port,
            properties=properties,
            server=info.server,
            parsed_addresses=info.parsed_addresses(),
        ))
        _LOGGER.info("briard: announced %s in Home Assistant's mDNS record", url)

def _broker_listening():
    """Is there actually a broker on the node? Blocking; called in the executor."""
    try:
        with socket.create_connection((BROKER_HOST, BROKER_PORT), timeout=5):
            return True
    except OSError:
        return False

async def _wire_mqtt(hass):
    """Point Home Assistant at the node's broker, once, if nothing else has.

    THE ONLY RULE, and it is deliberately blunt: if Home Assistant holds ANY mqtt config entry —
    ours, the household's, disabled, ignored, broken — this does nothing, ever. Only a completely
    empty slot is filled.

      * mqtt is `single_config_entry: true`, so the household gets exactly one. A household
        pointing Home Assistant at their own broker must never find that slot taken by a
        localhost entry they did not ask for, and "any entry at all" is the cheapest rule that
        cannot get that wrong.
      * It is how the refusal is STORED rather than inferred. Disabling the entry leaves it in
        place — `async_entries` counts ignored and disabled ones — so a household that disables
        ours never gets it back. That durable no lives in Home Assistant's own store, on the
        replicated volume, rather than in a marker beside it that could disagree.
      * DELETING is not disabling, and that is the sharp edge worth knowing: a deleted entry
        leaves an empty slot, so the next Home Assistant start puts it back. It is close to what
        upstream does for a discovered integration (removing one fires rediscovery), and the
        cadence is the point — the trigger is an HA start, not a timer, so nothing "pops" while
        somebody is looking at the screen.

    A FLOW AND NOT A PLANTED ENTRY, for the reason the flow API version had: HA's own
    `try_connection` runs on submit, so a broker that is not answering yields an error instead of
    an entry pointing at nothing, and nothing here writes a storage format we do not own.
    """
    if hass.config_entries.async_entries("mqtt"):
        return
    # A broker must actually be there: checked with a socket rather than a flow left to fail, since
    # an abandoned flow is visible clutter in the household's UI, and a node with no broker would
    # leave one at every start forever.
    if not await hass.async_add_executor_job(_broker_listening):
        return

    result = await hass.config_entries.flow.async_init("mqtt", context={"source": SOURCE_USER})
    flow_id = result["flow_id"]
    # Fill the form it shows, not the one a release described. 2026.9 folded the broker step's
    # advanced options into a required, collapsed `other_settings` section, whose two answers
    # without a default are the TLS questions -- for a plaintext broker on localhost, no client
    # certificate and no verification, as the basic form implied before 2026.9. Earlier releases
    # refuse the key as extra, so the form's own schema says which shape this is and the version
    # never has to.
    answer = {"broker": BROKER_HOST, "port": BROKER_PORT}
    fields = {str(key) for key in getattr(result.get("data_schema"), "schema", {})}
    if "other_settings" in fields:
        answer["other_settings"] = {"set_client_cert": False, "set_ca_cert": "off"}
    try:
        result = await hass.config_entries.flow.async_configure(flow_id, answer)
    except Exception:
        _abort(hass, flow_id)
        raise
    if result["type"] != FlowResultType.CREATE_ENTRY:
        # A form back means the broker refused the connection between the socket check and the
        # submit. Never leave the half-finished flow behind: the household would have to dismiss
        # it in their UI, which is what this design exists to avoid.
        _abort(hass, flow_id)
        _LOGGER.warning("briard: Home Assistant did not accept the broker: %s", result.get("type"))
        return
    _LOGGER.info("briard: pointed Home Assistant at the node's MQTT broker")

def _esphome_listening():
    """Is ESPHome's dashboard on the node? Blocking; called in the executor."""
    try:
        with socket.create_connection((ESPHOME_HOST, ESPHOME_PORT), timeout=5):
            return True
    except OSError:
        return False

async def _wire_esphome(hass):
    """Tell Home Assistant where ESPHome's dashboard is, with the message Supervisor sends.

    On HAOS the ESPHome add-on announces itself through Supervisor's discovery, and Home
    Assistant's esphome integration takes it in its `hassio` step, which stores the address and
    asks nothing: from then on it reads each device's key from the dashboard when a device is
    adopted, and offers each device's firmware update. This starts that same step with the same
    message, so what Home Assistant does with it is its own code's. Nothing in the step asks
    whether a Supervisor exists.

    At every start and nudge while the dashboard answers: the step does nothing when it already
    holds this address, so the cost of asking again is a socket and an aborted flow, which the
    household never sees. A dashboard that does not answer is not told: a node without ESPHome
    never loads the esphome integration on its account. When ESPHome is gone, the planter drops
    the address Home Assistant stored, before its next start (plant.py), since without a
    Supervisor nothing else would.
    """
    if not await hass.async_add_executor_job(_esphome_listening):
        return
    await hass.config_entries.flow.async_init(
        "esphome",
        context={"source": SOURCE_HASSIO},
        data=HassioServiceInfo(
            config={"host": ESPHOME_HOST, "port": ESPHOME_PORT},
            name="ESPHome",
            slug=ESPHOME_SLUG,
            uuid="briard-esphome",
        ),
    )

# The slug Home Assistant stores the dashboard under, which the planter reads back to know the
# stored address is the one this wrote.
ESPHOME_SLUG = "esphome"

def _abort(hass, flow_id):
    """Drop a flow that is still in progress; a finished one is already gone."""
    try:
        hass.config_entries.flow.async_abort(flow_id)
    except Exception:  # noqa: BLE001 — UnknownFlow is the normal case here
        pass
