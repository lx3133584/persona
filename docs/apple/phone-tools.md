# Phone data tools

`apple/Persona/PhoneTools/`: wraps iPhone capabilities as MCP tools so Claude on a computer can operate phone data. Toggles and authorization are under Settings › Devices & Persona Server › This iPhone (called "Phone data" before 2026-11-01).

Route: Claude calls a `phone_*` tool → `personad mcp` → node.sock → hub → an online device (iPhone or iPad, WebSocket `tool_call`; which one: "Which device takes a call" below) →
the app queries/writes locally → `tool_result` returns along the same route.

Device tool descriptions and schemas are registered by the app (iOS `apple/Persona/PhoneTools/`). The hub adds an optional `queue_if_offline` parameter to confirmed writes and supplies its own queue management tools from `server/internal/prompts/mcp/phone/` (`docs/assistant/prompts.md`, "MCP tools"). `personad mcp` adds `file` and `trim` to `phone_clipboard_set` (see "Copying a file to the clipboard").
A conversation lists its tools once (`personad mcp` says `listChanged: false`): when the manager can't reach the hub for the phone's tools then, it asks again briefly, then lists the ones the hub last gave, so a hub restart does not leave a conversation without them (#6422).

Mail tools `mail_*` use the same `personad mcp`, but execute on the hub without going through the phone; see "Mail tools (mail_*)" below.

## Which device takes a call

Several of the owner's devices can offer phone tools at once: an iPhone and an iPad on one account.
Each call goes to one of them (`callPhoneWithWait` in `server/internal/hub/hub.go`, `server/internal/hub/phone_primary.go`):

- **Automatic** (the default, nothing chosen): among the connected devices that registered the tool, a real device
  before a simulator, then the one that sent a message last. With none connected, the hub wakes the iOS device that
  registered the tool most recently (silent push, at most one per device every 30 seconds) and waits up to 20 seconds
  for a phone that offers it.
- **A primary device** (#12019): the owner picks one in Settings › Devices & Persona Server › Devices & Pairing › Devices on iPhone or iPad (`PUT /api/v1/phone/primary`,
  `docs/protocol/protocol.md` "Authentication"). The hub keeps it in its own settings (`phone.primary`), one value for
  every client. While the primary device offers the tool (connected: what its app offers now; away: its latest
  registration):
  1. connected, it takes the call, even when another device was active more recently;
  2. not connected, the hub wakes it (iOS only) and waits up to 20 seconds for it
     alone: another device connecting meanwhile does not end the wait;
  3. still away, another connected device that offers the tool answers, in the automatic order. With none, the call
     fails naming the primary device (`tools/phone_primary_offline.md`).

  A primary device that cannot be reached (switched off, or Persona force-quit so the silent push never wakes it)
  costs every call that wait before another device answers; choosing Automatic while it is away avoids it.

  The clipboard tools (`phoneOnScreenTools`) are never woken for: a connected primary device takes them, otherwise
  another connected device, otherwise the usual "open Persona" answer. Queued writes ("Offline write queue" below) wait
  for the primary device: they are queued while it is away, even when another device is connected, and delivered to it
  when it connects. When the primary device does not offer the tool (that data source is off there, or the device does not support it), the call follows the automatic order.
- **Saying which device answered**: whenever a primary device is chosen and another device answers, the result tells
  the model so, with both devices' names (`tools/phone_stand_in.md`), so the assistant can tell the owner where an
  answer came from, a location above all. A result that is one JSON object gets the note as its `device_note` field,
  because the map and quick-result cards read that object from the result's text blocks joined into one; any other
  result gets the note as a text block of its own.
- Revoking the primary device's credential ends the choice: Settings › Devices & Persona Server › Devices & Pairing › Devices shows Automatic again, and calls follow
  the automatic order.
- **Connected without the tool** (#18121): when a phone is connected but its app does not offer the tool called (the
  data source is off or not allowed there), the hub
  answers at once that the phone is connected and the source is off (`tools/phone_tool_not_offered.md`), never that
  it is not connected. A connected device is not woken: its app is already there. A device's newer registration
  replaces the older ones under the same credential (a reinstall keeps the credential and starts a new push id), so
  tools no app offers any more are not listed to the model or woken for (`dropReplacedPhoneToolsLocked`,
  `ReplacePhoneTools`).

- **Foreground restrictions**. Clipboard reads and writes require the app to be active. The hub never wakes a phone for these tools. The app verifies the pasteboard change before reporting success.

## Registration and toggles

| Entry | Purpose |
| --- | --- |
| `PhoneToolRegistry.all` | All tools (ignoring toggles), used by tests and settings |
| `PhoneToolRegistry.enabledSpecs()` | Only data sources that are on and allowed, or on and not asked yet where the first use asks (`PhoneDataSource.offered`); sent in `register_phone` after connecting to the hub and after a call asked iOS |
| `PhoneToolRegistry.call(name:args:confirm:)` | Executes one call, never throws: failure becomes `isError=true` + explanation |
| `PhoneToolRegistry.authorizationStatus(_:)` / `requestAccess(_:)` | Displays status and requests permission in settings |

Each data source (contacts / calendar / reminders / location / photos / device / clipboard / notifications, and on iPhone the system
integrations alarms / messages / calls / shortcuts / media / home) can be disabled individually in settings. Disabled sources
no longer appear in `enabledSpecs()`, so the model cannot see their tools, and calls are rejected too (preventing old sessions from continuing to call them).
The iPhone integrations act outside Persona, so they start **off** (`PhoneDataSource.iPhoneOnly`): the user turns each one on; the older sources start on.
A source that is on but refused is not offered either. One that iOS hasn't asked about yet is offered when its first use asks
(see "Permissions"), so the switch in Settings shows it on: the switch always says what the hub is offered.

## Tool catalog

| Tool | Permission required | Confirmation | Description |
| --- | --- | --- | --- |
| `phone_contacts_create {given_name?, family_name?, company?, job_title?, phones?, emails?}` | Contacts | **Yes** | New contact (#2286, `CNSaveRequest`); needs a name or a company; phones / emails are `{value, label?}` |
| `phone_contacts_update {id, …, replace?}` | Contacts (full; limited sees only shared contacts) | **Yes** | Adds phones / emails next to the existing ones (duplicates skipped); a field with another value is overwritten, and phones / emails replaced, only with `replace: true`. Notes are not written (`CNContactNoteKey` needs a special entitlement) |
| `phone_contacts_search {query, limit?}` | Contacts | No | Fuzzy search by name, company, job title, email, or phone number (numbers may contain spaces/dashes); returns name, company, job title, labeled phone numbers and emails, and birthday (`--MM-DD` if no year) |
| `phone_calendar_events {start?, end?, query?, limit?}` | Calendar (full access) | No | Defaults to midnight today through 7 days later; returns id, title, start/end, all-day flag, calendar name, location, first 300 characters of notes, and attendees |
| `phone_calendar_create_event {title, start, end, location?, notes?, all_day?, calendar?}` | Calendar | **Yes** | Creates an event, selects a calendar by name, falls back to the default calendar |
| `phone_calendar_update_event {id, occurrence_start?, span?, title?, start?, end?, location?, notes?, all_day?}` | Calendar | **Yes** | Changes or reschedules an event (#2276); a new start alone keeps the length. A repeating event (`recurring: true` in `phone_calendar_events`) needs `occurrence_start`, and `span` `this` (default) or `future`; without it the tool refuses rather than guess. The card shows before → after |
| `phone_calendar_delete_event {id, occurrence_start?, span?}` | Calendar | **Yes** | Deletes (cancels) an event or one occurrence, same rules |
| `phone_reminders_list {list?, include_completed?, limit?}` | Reminders | No | Defaults to incomplete only; returns id, title, due date, completion, priority, list, and first 300 characters of notes |
| `phone_reminders_create {title, due?, notes?, list?, priority?, location?}` | Reminders | **Yes** | Creates a reminder; priority 0/1–4/5/6–9. `location {title, latitude, longitude, radius_meters?, trigger: arrive\|leave}` makes it go off on arriving at or leaving a place (#6564, "Reminders by place" below) |
| `phone_reminders_update {id, title?, due?, notes?, priority?, list?, location?}` | Reminders | **Yes** | Changes only the fields given; `due: null` removes the due date, `notes` replaces the notes (`null` removes them), `list` moves it, `location: null` stops it going off at a place; the card lists every field that changes (#2277) |
| `phone_reminders_complete {id}` | Reminders | **Yes** | Marks complete (using the id returned by `phone_reminders_list`) |
| `phone_reminders_delete {id}` | Reminders | **Yes** | Deletes a reminder the user no longer needs |
| `phone_location_current {}` | Location (While Using; Always also while Persona isn't open, "Location when Persona isn't open") | No | One-shot location, waits up to 15 seconds; returns latitude/longitude, accuracy, altitude, time, time zone, and reverse-geocoded address |
| `phone_location_search {query, limit?}` | Location | No | Finds a place by name or address (MapKit): name, address, latitude, longitude, up to 10 |
| `phone_maps_search_nearby {query, latitude?, longitude?, radius_meters?, limit?}` | Location | No | Places around the current fix (or the given point), nearest first: name, address, coordinates, distance, category, phone, website and the source (#2281). MapKit gives apps no opening hours; the result says so |
| `phone_maps_navigate {latitude, longitude, name?, mode?}` | None (foreground) | No | Opens directions in Apple Maps (`driving` / `walking` / `transit`) and returns `opened: maps`: navigation runs in Maps, not in Persona |
| `phone_maps_route {latitude, longitude, name?, mode?, from_latitude?, from_longitude?}` | Location | No | Works out a route with `MKDirections` and opens nothing (#5544): from Maps' own idea of where the phone is (`MKMapItem.forCurrentLocation()`) or the start given, to the destination, by `driving` / `walking` / `transit`. Returns the distance in meters, the expected time in seconds, the route's name and its line simplified to at most 48 points (`RouteLine`, Douglas–Peucker); transit has the time and distance only, as Apple Maps gives apps no transit line. The prompt asks for it on "how far / how long" and keeps `phone_maps_navigate` for when the user wants to go |
| `phone_photos_recent {limit?, days?, screenshots_only?}` | Photos (read) | No | Recent photo/video metadata: local id, time, type, dimensions, screenshot/favorite flags, duration, latitude/longitude |
| `phone_photo_get {id, max_size?}` | Photos (read) | No | Returns the JPEG image itself (default longest edge 1280, quality 0.7) + metadata |
| `phone_device_info {}` | None | No | Model identifier, iOS version, battery and charging state, Low Power Mode, storage, network type, time zone, language, thermal state, the app's `app_version`, `app_build` and `app_channel` (`debug` / `release`); on iOS also `build` (`commit`, `dirty`, `branch`, `built_at`, `builder`, `xcode`, `swift`, `configuration`, `bundle_id`: a Debug build has them all, a Release build the commit) and `runtime` (`hub_host`, `hub_version`, `hub_connection`, `launched_at`). `build` and `runtime` are `AppDebugInfo` (`apple/Persona/App/BuildInfo.swift`), the same value Settings › About › Debug Info shows and copies (#12926); any field may be missing (older apps), and the hub relays the result as it is |
| `phone_clipboard_get {}` | None (foreground; system paste prompt) | No | Reads clipboard text |
| `phone_clipboard_set {text}` or `{file, trim?}` | None (foreground) | No | Replaces clipboard text; `file` copies a text file from the agent's computer without the model reading it (see "Copying a file to the clipboard") |
| `phone_notify {title, body, delay_seconds?}` | Notifications | No | Local notification, optionally delayed up to 24 hours |
| `phone_alarms_list {}` | Alarms (AlarmKit) | No | Persona's own alarms and timers (#2278): id, label, state, time / repeat days, timer length. The Clock app's alarms are invisible to apps |
| `phone_alarm_create {time, repeat?, label?}` | Alarms | **Yes** | `time` is `HH:mm` (next occurrence, or weekly on `repeat` days) or one ISO 8601 moment; rings through silent mode and Focus |
| `phone_timer_start {seconds, label?}` | Alarms | **Yes** | Countdown timer, 1 s – 24 h |
| `phone_alarm_cancel {id}` / `phone_alarm_pause {id}` / `phone_alarm_resume {id}` | Alarms | Cancel only | Only ids of Persona's own alarms |
| `phone_messages_compose {recipients, body}` | None (foreground) | System sheet | Prefills `MFMessageComposeViewController` (#2279); the user sends or cancels there and the result is `sent` / `cancelled` / `failed`. Nothing is sent silently, nothing is read |
| `phone_call_start {number, kind?, name?}` | None (foreground) | **Yes** | iOS: `tel:` / `facetime:` / `facetime-audio:` (#2280); one number only (letters or two numbers are refused), then iOS asks again. The result says the call was handed to iOS. It does not confirm a connection |
| `phone_shortcuts_list {}` / `phone_shortcuts_forget {name}` | None | No | The Shortcuts the user allowed (#2283), kept on the phone |
| `phone_shortcuts_register {name, purpose?}` | None | **Yes** | Allowing a shortcut is the confirmation; after that it runs without asking |
| `phone_shortcuts_run {name, input?}` | None (foreground) | No | Only an allowed shortcut; `shortcuts://x-callback-url/run-shortcut` with `x-success` / `x-cancel` / `x-error` back to `persona://shortcut-callback/…` (`ShortcutCallbacks`, handled first in `onOpenURL`). Waits 90 s for the callback, then says no answer came |
| `phone_media_play {query, kind?}` | Apple Music (MusicKit) | No | Searches the catalog and plays the best song / album / playlist in the Music app (`SystemMusicPlayer`, #2284); without a subscription that can play the catalog it says so |
| `phone_media_control {action}` | Apple Music | No | play / pause / next / previous / status of the Music app's player; other apps cannot be controlled |
| `phone_music_create_playlist {name, songs, description?, play?}` | Apple Music (MusicKit) | **Yes** | Searches the catalog for each song (one search per entry), creates the playlist in the user's library (`MusicLibrary.createPlaylist`, iOS 16+) and, unless `play` is false, plays it with `SystemMusicPlayer`; returns the playlist, the songs added and the searches that found nothing; needs a subscription that can play the catalog |
| `phone_music_snapshot {recent_limit?, playlist_limit?}` | Apple Music (MusicKit) | No | Returns one JSON object with now playing, recently played songs and library playlists, for the Music extension's `applemusic_iphone_sync`; reads only, never changes the library or playback |
| `phone_media_open {service, query}` | None (foreground) | No | Opens a Spotify or YouTube search (their universal links); the result says `playing: false` |
| `phone_home_list {}` | Home (HomeKit) | No | Homes, rooms, accessories (reachable, security-sensitive, controls with last known values) and scenes (#2285) |
| `phone_home_control {accessory_id, control, value}` | Home | **Yes** | power / brightness / target_temperature / lock / door, one change per call; locks, garage doors, security systems, doors and windows get a warning line on the card; an unreachable accessory fails without writing |
| `phone_home_run_scene {scene_id}` | Home | **Yes** | Runs a scene; the card says when it touches a security accessory |

In the Persona chat on iPhone, the results of `phone_location_current`, `phone_location_search` and `phone_maps_search_nearby` are also drawn as a map card under the turn's work line, with numbered pins and Directions to Apple Maps (#5543), a route `phone_maps_route` worked out as its line with the mode, time and distance and a labeled Start in Maps (#5544, #6177), and directions `phone_maps_navigate` opened in Maps as the destination's card with its mode and a button that opens them again (#5545; instant result cards in `docs/assistant/unified-entry.md`). The tool calls stay folded.

Coordinates are WGS-84 everywhere, mainland China included: Core Location, MapKit's search (`MKLocalSearch`, `CLGeocoder`), `MKMapSnapshotter` and `MKDirections` take and give WGS-84, and MapKit shifts the mainland map (GCJ-02) itself. Nothing in Persona converts, so a place found by search, the phone's own fix and a saved place agree, and a reminder's circle is where the user meant (`docs/lessons/ios.md`, "MapKit speaks WGS-84 in mainland China too").

### Reminders imported as to-dos (#4009)

Under Settings › Devices & Persona Server › This iPhone, once Reminders is on, **Import into To-dos** (off by default) sends the incomplete
reminders of the lists the user leaves on (all of them at first) to the hub, which makes to-dos of them, one way
(`RemindersImport`, `RemindersImporter`; `docs/assistant/todos.md`, "Imported from Reminders"). It runs on launch, on
return to the foreground and when the Reminders database changes while the app is in front, and sends nothing when the
batch is the same as the last one the hub took.

### Reminders by place (#6564)

"Remind me to buy milk on the way home": the assistant writes a reminder with a location alarm (`EKAlarm.structuredLocation` and `proximity`), and iOS watches the circle itself, like a reminder made in the Reminders app. Persona needs no background location and no "Always" permission; the alarm goes off on the phone and the watch even when Persona is closed. A location alarm goes off once.

- **When it goes off is the assistant's call** (`server/internal/prompts/assistant/claude_md.md`): something to do on the way is leaving where the user set out from; something to do once there is arriving. It says which it chose, and `phone_reminders_update` changes it.
- **Places** (home, office) are the user's saved places, below; the assistant reads them with `list_places` and never takes a place's coordinates from memory.
- **No duplicates**: the assistant lists reminders first and changes the matching one. "Done" completes it and "not needed" deletes it.
- The radius defaults to 150 m (100–2000): fixes indoors are often 50–100 m off, so a smaller circle misses.
- Not yet: going off near any shop of a kind ("when I pass a supermarket").

### Saved places (#1598)

The places reminders by place go off at belong to the user, not to the assistant's memory: **Settings › Assistant › Saved Places** lists them and lets the user add, change and delete them (`SavedPlacesView`, `SavedPlacesModel`). A place is a name (what the user calls it in a chat), an address, coordinates and the reminder's radius (150 m by default, 100–2000). The editor (#4248) puts a map first, there from the start: a saved place opens centered on it, and a new one on the user when location access is already allowed (the editor never asks by itself; Use Current Location does), else wherever MapKit opens. The place is set in three ways:

- **Search**: suggestions follow what is typed (`MKLocalSearchCompleter`, addresses and places, favoring the area the map shows); picking one looks up its coordinates and address (`LocationTool.find(_:)` for a suggestion). The keyboard's Search key runs a full search (`LocationTool.find(_:limit:near:)`, the same search as `phone_location_search`, which passes no region so its answers are unchanged). MapKit's "nothing there" says no places were found; any other failure says the search couldn't run.
- **Use Current Location**, which asks for When In Use access once.
- **A tap on the map** moves the place there and looks up its address. The map pans and zooms; a tap on a far-out map (much more than the place's own span) zooms in on the place, otherwise the user's zoom stays.

The circle on the map follows the reminder's radius. Delete from the list (swipe or context menu) asks first, like the editor's Delete, and a full swipe does nothing.

- **Kept by the manager** in its settings (`assistant.places`, `server/internal/assistant/savedplaces/places.go`), per manager. `GET/POST /api/v1/assistant/places`, `PUT/DELETE /api/v1/assistant/places/{id}` (`docs/protocol/protocol.md`); names are unique (case aside), writes need full credentials.
- **The assistant** reads them with `list_places` before a reminder by place, and before a route or directions to or from a place the user names ("how long to get home", "directions to the office": the saved place's coordinates go to `phone_maps_route` or `phone_maps_navigate`, #6386) instead of searching Apple Maps for "home". When a place is missing, it finds it with the user (`phone_location_current` there, or `phone_location_search` and the user's pick) and keeps it with `save_place`, which adds the place or changes the one of the same name; so whatever it uses, the user sees and can correct.
- Changing a saved place does not move the reminders already set: each reminder keeps the coordinates it was made with.

Tools by platform:

- **iOS**: the Home tools require a build with the HomeKit capability ("iPhone system integrations" below).

### iPhone system integrations (#2276–#2286)

Code: `CalendarTool`, `RemindersTool`, `ContactsTool` (changes), `MapsTool`, `AlarmsTool`, `MessagesTool`, `CallTool`, `ShortcutsTool`, `MediaTool`,
`HomeTool`, shared helpers in `SystemTools.swift` (`SystemAccess`, `Foreground`, `CardTime`). Tests: `PhoneSystemToolsTests`.

- **Done means done**: a tool that only hands over to another app says so (`opened: maps`, `handed_to_ios`, `playing: false`, `result: cancelled`);
  the assistant's prompt tells the model to say it the same way (`server/internal/prompts/assistant/claude_md.md`).
- **No guessing**: a repeating event without `occurrence_start`, a call string with two numbers, a contact field that already has another value
  (without `replace`), a shortcut the user did not allow and an id that is not one of Persona's alarms are refused with a sentence the model can act on.
- **Foreground**: messages, calls, Maps, Shortcuts and Spotify / YouTube need Persona on screen (`Foreground.require`): iOS only opens another app, or
  shows a sheet, for the app in front. In the background they fail and ask the user to open Persona.
- **The hub waits for the user** on every tool with a card and on `phone_messages_compose` (`phoneConfirmedTools`, 30 minutes).
- **Alarms** need `NSAlarmKitUsageDescription` and iOS 26+ (absent on iOS 18). A timer's countdown is drawn on the Lock Screen and in the
  Dynamic Island by `AlarmLiveActivity` in the widget extension (`docs/apple/live-activity.md`, "Alarms and timers (AlarmKit)"); the alert rings as the Clock app's.
- **Apple Music** needs `NSAppleMusicUsageDescription` and the MusicKit app service on the App ID (developer account); without the service catalog
  requests fail and the tool reports it.
- **Home** needs the HomeKit capability on the App ID and the `com.apple.developer.homekit` entitlement, a signing change for the owner of the
  developer account. Until a build sets both and `PERSONA_HOMEKIT=YES` (Info.plist `PersonaHomeKit`, `HomeAccess.isBuilt`), the Home source is not
  shown and its tools are never offered. Both come from one switch: config.json `app.homekit: true` makes `scripts/persona_config.py xcconfig` add
  the entitlement to the generated `apple/PersonaOptIn.entitlements` and write `PERSONA_HOMEKIT = YES` (`docs/operations/config.md`); turn the
  capability on for the App ID first. `HMHomeManager` (which asks for permission) is only made after the user turns Home on.
- **Share Extension** (#2282): Share › Persona from any app (Safari pages as title and link, Photos pictures, Files and other apps' files, text) is a separate path from these tools and from the composer's photo, camera and file pickers; it is described in `docs/apple/ios.md` ("Share to Persona (#4586, #1460)").

Results are consistently pretty-printed JSON text (`ToolContent.text`), with all timestamps in ISO 8601 including the local time-zone offset; date fields use
`yyyy-MM-dd`. `phone_photo_get` also includes a `ToolContent.image`.

### Alarms and timers page

AlarmKit alarms don't show in the Clock app, so before #12805 an alarm Persona set was visible nowhere until it rang. **Settings › This Device ›
Alarms and Timers** (`AlarmsPage`, iOS 26+ like the tools; also in Settings search) lists every alarm and timer Persona set. It serves
anyone who asked the assistant for one.

- **Rows**: the name from `AlarmsTool.Labels` ("Alarm" / "Timer" without one), the time on the phone's clock or a timer's time left, how it
  repeats (once, every day, weekdays, weekends, or the days) or a timer's length, and the state (scheduled, counting down, paused, ringing).
  Timers come first, ringing ones on top. A timer's time left comes from the Live Activity AlarmKit runs for it
  (`Activity<AlarmAttributes<PersonaAlarmData>>`): AlarmKit's `Alarm` has no fire date. Until the activity agrees with the alarm's state,
  the row has no digits, and the feed reads it again for up to three seconds.
- **Actions**: Delete on every row, after a confirmation (swipe or long press); Pause / Resume on a counting or paused timer. They call
  the tools' own `AlarmsTool.cancel` / `pause(_:resume:)`, so a deleted alarm's label goes the same way as with `phone_alarm_cancel`. The
  row changes at once, and AlarmKit's next list confirms it (`AlarmsPageModel.merge`).
- **Live**: it follows `AlarmManager.shared.alarmUpdates` (`AlarmFeed`) only while the page is in front (`.tabActiveTask`). Leaving the page
  or its tab, or the app going to the background, stops listening; coming back reads the list again.
- **Permission**: opening the page never asks. Not asked yet: Allow Alarms asks. Refused: Open Settings. Same pattern as Settings ›
  Meetings' calendar access.
- **Data and tests**: AlarmKit is read into `AlarmEntry`, a plain value (`AlarmEntry(id:state:schedule:countdown:label:activity:)`), and the
  page reaches AlarmKit only through `AlarmsPageModel.Deps`. `AlarmsPageTests` builds rows from AlarmKit's own types and drives the
  model with a fake. `-openAlarms list|empty|denied|notAsked` (DEBUG) opens the page on made-up data for screenshots, so AlarmKit's
  prompt never shows.

## Confirmation flow

Writes (create / change / delete event, create / change / complete / delete reminder, create / change contact, alarms and timers,
calls, allowing a shortcut, Home changes and scenes) carry a `confirmation` closure; before execution, the app shows a confirmation card with a summary such as "Create event ‘…’ 14:00 → 15:00". If the user denies, the tool returns `isError=true` with `The user declined on the phone.`. Confirmation covers only one call;
if Claude calls again, it asks again.

- **One at a time** (#4456, `PhoneConfirmations`): a write that comes while another is on screen waits behind it and shows once that one is answered.
  Each answer goes to the confirmation it names: dismissing the dialog denies only the one it showed, and an answer counts once.
- **How long the hub waits** (`phoneConfirmWait` in `server/internal/hub/hub.go`, #4427): a confirmed write waits up to 30 minutes, other phone calls 2 minutes.
  The clock starts when the hub sends the `tool_call` to the phone (after waking it, if it had to), not when the dialog shows: a write queued behind another
  has less of its 30 minutes left when its turn comes, and the hub may have stopped waiting already. An approval after that is still carried out on the phone,
  and the agent was told to check before calling again. Claude Code's own limit for a silent MCP call is also 30 minutes; `personad mcp` sends progress
  while the call waits, so the hub's reply is the one the agent gets (#1498, `docs/protocol/protocol.md` "MCP tools").
- **Full autonomy** (#26270): when the owner chose the `autonomous` orchestration policy, the hub adds `"autonomous": true` to the
  `tool_call` of a write its `phoneToolAutonomousEligible` allows. iOS
  (#26391, `PhoneToolRegistry.autonomousEligible`, `ServerEvent.toolCall`'s `autonomous`) checks the same rule again on the phone and only then
  skips the card; the arguments are still checked, and the source switch,
  permission, foreground and same-`call_id` checks still apply. On iOS the call queues no card in `phoneConfirmations`, so it never
  waits behind another write's card, and iOS's own permission dialog still shows on a source's first use; iOS also asks for a home
  control with no readable `control`. Clipboard writes with a `file`,
  and lock, door, garage door or security system controls always ask. Without the flag (or with any value but a JSON `true`) the card
  is shown as before.
- **A result while the socket is down** (#4456, `ToolResultOutbox`): Allow tapped just as the app comes back from the background can land before the socket
  has reconnected. The result is kept (only tool results, at most 16 per hub group) and sent once that group connects again; the hub matches it to the call
  by `call_id` whatever connection it comes on. One older than 30 minutes is dropped: the hub no longer waits for it.

Reads do not interrupt the user, but every call leaves a `tool_call` / `tool_result` record in the session.

`phone_clipboard_set` and `phone_notify` also change things on the phone, but do not show confirmation. Confirmation happens in the app; the hub's `connector_gate` does not govern phone tools. `mail_send` confirmation is requested by the hub under different rules; see the next section.

## Offline write queue

A caller can opt into hub storage by adding `"queue_if_offline": true` to one of the five confirmed writes:
`phone_calendar_create_event`, `phone_reminders_create`, `phone_reminders_update`, `phone_reminders_complete`,
or `phone_reminders_delete`. The hub adds the optional boolean and its description to the
registered schema, then removes it before forwarding arguments to the app, so existing apps need no update.
Read tools, `phone_clipboard_set`, and `phone_notify` cannot be queued. A write must also appear in a retained phone
registration; the hub refuses tools that no registered phone offers.

- **Default unchanged**: omitting the parameter, or setting it to false, uses the existing call and background wake path;
  an unreachable phone still returns an error. With true and no connected device offering that tool (with a primary
  device chosen that offers it: while that device is not connected), the hub saves the request immediately and
  returns its queue record and opaque `id`. After admission, it also attempts a silent push
  in the background using the same device selection and 30-second throttle as ordinary calls. The caller waits for
  neither the push nor reconnection. Without push configuration this attempt does nothing; the entry waits for the
  app to connect. With a connected device, the call runs normally and waits for its result. An error after sending
  never turns into a new queue entry.
- **Confirmation still required**: accepting a queue entry does not mean the write happened. When a phone registers
  the needed tool, one delivery loop sends queued entries in their original order among the currently available tools,
  waiting for each result before sending the next; an entry for a tool the primary device offers goes only to that
  device ("Which device takes a call"). Every delivery uses the normal app confirmation flow and starts its
  own `phoneConfirmWait` deadline (30 minutes). Registration does not wait for queue delivery, and a tool unavailable
  on every connected device stays queued.
- **Deduplication before delivery**: a queued entry with the same tool and normalized JSON arguments returns the existing
  ID. Object key order and whitespace do not matter. Once delivery starts, this is no longer a deduplication guarantee:
  query the ID instead of submitting the operation again.
- **Durable, with no automatic resend**: queued entries survive hub restarts. A delivered request whose confirmation
  times out or whose connection closes becomes `uncertain`; the same applies to entries still `delivering` at hub startup.
  The hub never automatically resends these entries. A later app result cannot turn an uncertain write into a retry.
  Check the phone's actual calendar or reminders before deciding whether another write is needed.
- **Bounded storage**: the hub accepts at most 100 pending entries (`queued` plus `delivering`), with at most 64 KiB of
  JSON arguments per entry. Cleanup runs only when admitting a write or recording a delivery result: it removes
  terminal records older than 30 days and keeps at most 1,000 terminal records. Reads, cancellations, and startup
  recovery do not delete records, so older or excess terminal records remain visible until the next cleanup; the
  total stays bounded at 1,100 records. Results are limited to 64 KiB; a larger result is replaced by an explanation
  while preserving its success, decline, or failure state. Queued entries do not expire. A full pending queue rejects
  new entries; it does not discard accepted writes.

Queue management is available to computer sessions through the same MCP route, including while every phone is offline:

| Tool | Result |
| --- | --- |
| `phone_write_queue_list {id?}` | `{items: [...], pending_count: N}`; omit `id` for all retained records, or supply it to inspect one; `pending_count` counts all queued and delivering entries |
| `phone_write_queue_cancel {id}` | Cancels only a still-queued entry and returns its record; repeating an already-cancelled ID is safe, and an already-sent confirmation cannot be recalled |

Each record contains `id`, `tool`, `args`, `state`, `created_at`, `updated_at`, and an optional `result` in `ToolResult`
format (the phone reply or a hub explanation). States are `queued`, `delivering`, `succeeded`, `declined` (the user explicitly denied it), `failed` (a tool
error, such as missing permission), `uncertain`, and `cancelled`. Preserve the distinction between `declined` and an
unanswered confirmation; only the explicit phone decline result means the user refused.

The authenticated hub API exposes the same list and cancellation operations at `GET /api/v1/phone/write-queue` and
`POST /api/v1/phone/write-queue/{id}/cancel` (see `docs/protocol/protocol.md`, "Phone write queue"). Clients can poll the
list and use `pending_count` for a pending-write badge. The iOS queue screen and badge are not implemented;
existing apps continue to show the usual per-write confirmation cards.

## Copying a file to the clipboard

`phone_clipboard_set` takes either `text` or `file` (#3947). `file` is the absolute path of a text file on the computer
the agent runs on; for the assistant, that is the hub machine. It is for secrets (API keys, tokens, passwords): the model
sends only the path and never sees the text, so the text stays out of its context, its transcript and Claude Code's
safety checks. `trim` (default true) removes line breaks at both ends, since key files usually end with one.

- **Who reads it**: `personad mcp` (`server/internal/mcpserver/clipboard_file.go`), the process Claude Code starts for
  the agent. It runs as the agent's user, inside the agent's sandbox when there is one (`docs/server/agent-sandbox.md`),
  so it reads only what the agent could read itself. It sends the phone an ordinary `{text}` call, so the iOS app and the protocol are unchanged. Not the node: it is not sandboxed, so a sandboxed agent could have it
  copy `hub.json` to the clipboard and read it back with `phone_clipboard_get`. Not the hub: it may run in a container
  or on another machine than the agent.
- **What it accepts**: an absolute path (`~` is not expanded) that resolves, after symlinks, inside the user's home
  directory. The file must be a regular file the same user owns (not checked on Windows), at most 64 KiB, and UTF-8
  text with no NUL or other control characters except tab, LF and CR. A leading byte order mark is dropped. The last
  part of the path is opened without following symlinks, and the opened file is checked again. A guest conversation's
  server neither lists `file` nor reads one. These rules keep the argument to its purpose. They are not a wall against
  the agent, which runs as the same user anyway.
- **What comes back**: `Copied the text of <path> to the phone's clipboard: N bytes, M characters, ending in "wxyz".`
  The last 4 characters are shown only for text of 16 characters or more. Refusals name the path and the rule, never
  the content. A phone answer that quotes the text is replaced. Nothing on the way (node, manager, hub) logs a call's
  arguments; the phone gets the text, as it does with `text`.
- `personad mcp` alone lists the two arguments (in `tools/list`); runtimes that reach phone tools another way
  (`docs/integrations/runtimes.md`) see the phone's own schema with `text` only.

## Mail tools (mail_*)

Mail tools are supplied by the hub's mail connector (`mailConnector` in `server/internal/extmgr/mail_connector.go`, with descriptions and parameters in `server/internal/prompts/mcp/mail/`). They connect to IMAP / SMTP on the hub, without going through the phone.
Both the assistant and Agents can use them (connector `AgentTools: mail_*`). See `docs/extensions/mail.md` for accounts and credentials.

| Tool | Confirmation | Description |
| --- | --- | --- |
| `mail_accounts {}` | No | Lists configured email accounts (id, name, address, provider); call before search or sending to get `account_id` |
| `mail_search {account_id?, mailbox?, query?, limit?, before_uid?}` | No | Searches mail, returning uid, subject, sender, time, and summary; omitting `account_id` searches all accounts' inboxes; `mailbox` defaults to INBOX; `limit` defaults to 20, maximum 200; `before_uid` pages backward. Gmail uses Gmail search syntax; other providers use server-side full-text search. If server search is unavailable, the hub matches subject, sender, and recipients in a recent batch (not body), returning `before_uid` for backward pagination |
| `mail_read {account_id, uid, mailbox?}` | No | Reads one message in full: headers, plain text, HTML, attachment list; does not mark read |
| `mail_send {account_id, to, cc?, bcc?, subject, text, html?, in_reply_to?, references?}` | **Yes** (hub asks) | Sends mail; `to` / `cc` / `bcc` are arrays of `{name?, email}`; for replies, set `in_reply_to` to the original Message-ID and `references` to its original References plus that ID |

`mail_send` confirmation is separate from phone writes: it is a connector write passing through the hub gate (`server/internal/connector/gate.go`).
If no rule matches, the default is confirm: the hub sends an approval card to the phone ("Send mail to …: subject"), returning `The user declined mail_send.` if denied;
`connector_gate` rules in the manager's manager.json can set allow (send without asking) or deny (reject outright). Writes in health chats always ask; allow rules do not bypass confirmation (`docs/assistant/health.md`).

## Permissions

System permissions are requested at two points: when the user turns a source on in Settings (`PhoneToolRegistry.requestAccess`), or on the first
actual use of a tool (#7659).

- **First use asks** for contacts, calendar, reminders, location, photos and notifications (`PhoneDataSource.asksWhenUsed`, iOS only). Their
  tools are offered while the source is on and iOS hasn't asked yet, so "remind me to buy milk when I get home" works for someone who never
  opened Settings. Before 2026-11-14 they were offered only once allowed: the model never saw them and could only guess that something was off.
  - `PhoneToolRegistry.call` checks the switch, then shows a write's confirmation card, then iOS's own permission dialog
    (`askOnFirstUse`), then runs the tool. A write the user turned down never asks iOS.
  - Allowed, the call goes on. Refused, it fails with where to allow it ("Permission denied … iOS Settings › Persona").
  - iOS shows the dialog only for the app in front. While Persona is not, the call fails with "open Persona on the iPhone and try again"
    and nothing is asked.
  - Calls that arrive together wait for one dialog.
  - Either answer posts `phoneAccessAnswered`, and `AppModel` registers again, so a refused source leaves the hub's list.
- **Settings only** for the iPhone integrations. They act outside Persona and start off.
- Previously denied permissions can only be changed in iOS Settings.

| Data source | Info.plist key | Authorization |
| --- | --- | --- |
| Contacts | `NSContactsUsageDescription` | `requestAccess(for: .contacts)`, full or limited |
| Calendar | `NSCalendarsFullAccessUsageDescription` | iOS 17+ `requestFullAccessToEvents()` |
| Reminders | `NSRemindersFullAccessUsageDescription` | iOS 17+ `requestFullAccessToReminders()` |
| Location | `NSLocationWhenInUseUsageDescription`, `NSLocationAlwaysAndWhenInUseUsageDescription` | `requestWhenInUseAuthorization()`; Always with `requestAlwaysAuthorization()`, only after the owner taps Allow (below) |
| Photos | `NSPhotoLibraryUsageDescription` | `.readWrite`, possibly limited (only user-selected photos are readable) |
| Notifications | None (runtime authorization) | `requestAuthorization([.alert, .sound, .badge])` |
| Alarms | `NSAlarmKitUsageDescription` | `AlarmManager.shared.requestAuthorization()` |
| Apple Music | `NSAppleMusicUsageDescription` (+ MusicKit service on the App ID) | `MusicAuthorization.request()` |
| Home | `NSHomeKitUsageDescription` (+ HomeKit entitlement, see above) | the first `HMHomeManager` |
| Messages, calls, Shortcuts | None | The user acts in iOS's own sheet or prompt |

### Location when Persona isn't open

`phone_location_current` reaches a phone that is not in front through the hub's silent push ("iOS limitations"). With
While Using, iOS gives an app its location only while it is in use: in front, and a few seconds after it leaves, so a
push-woken read usually fails. With Always it works (#13200, `apple/Persona/PhoneTools/BackgroundLocation.swift`):

- **Asked once, when it explains itself** (the owner's call, 2026-11-23). A read that fails while Persona is not in front
  with While Using answers the model "open Persona and try again" (`LocationTool.whileUsingRefusal`) and is remembered.
  The next time Persona comes to the front it shows `LocationAlwaysSheet` once: why now, when the location is read, that
  nothing records where the user goes, then Allow and Not Now. Only Allow calls `requestAlwaysAuthorization()`, and iOS
  shows its own Keep Only While Using / Change to Always Allow, once ever. Nothing asks at launch, and a first use still
  asks for When In Use (no provisional Always, whose second dialog iOS times).
- **Settings › Devices & Persona Server › This iPhone**, under Location while it is on: "Only while Persona is open" with **Allow
  Always** while iOS can still ask, **Open Settings** after; "Also when Persona isn't open" with **Open Settings**. Not
  asked yet and refused show no line: the switch says those, as for every source. No new switch.
- **The Always session**: from iOS 18 Always is effective only while the app holds `CLServiceSession(authorization:
  .always)` (WWDC24 10212), and a session with that goal asks iOS for Always whenever the app is in front. So Persona
  holds one only once iOS says Always and Location is on (`BackgroundLocationPolicy.runs`), never for an owner who
  hasn't chosen it; `BackgroundLocationTests` pins it.
- **A launch after a long move**: with Always and Location on, the significant-change service runs (about 500 m, at most
  every 5 minutes; cell and Wi-Fi, no GPS). Its only job is that iOS launches Persona again after it was ended, so a later
  push finds it; the fix is not kept or sent, and a launch in the background opens no hub connection
  (`AppModel.start`). `BackgroundLocation.launch()` runs first thing in `didFinishLaunching`, because Core Location keeps a
  relaunched app's session and service only a few seconds. No `location` background mode, no continuous updates, no
  blue indicator.
- **Swiped away**: a silent push never launches an app the user swiped away. Whether a significant change does, and
  whether pushes reach the app again after it, Apple's engineers have answered both ways, and there are reports that
  iOS 26.4 doesn't: checked on a device after release. Not done: the hub keeping the latest fix to answer from, a
  separate privacy decision.
- **Battery**: estimated under 0.1% a day for the reads and about 0.05–0.3% on a day of ordinary travel for the
  significant-change launches (#13200 has the sources); measured on a device from the iOS Battery page's daily use and
  background time.
- A few days after Always is given, iOS itself reminds the owner that Persona used the location in the background,
  with a map, and offers While Using again.

## Implementation notes

- Connection reuse per account does not apply: each tool creates its own query. EventKit's `EKEventStore` and `CNContactStore` are created on demand to avoid passing non-Sendable objects across actors.
- Convert all network/system callbacks to async with `withCheckedContinuation` + a one-shot `SingleResume` wrapper, ensuring callbacks triggered multiple times
  (Photos degraded image → original) do not resume twice.
- Blocking or delegate-based operations such as location, network state, and contact enumeration live in helpers outside MainActor
  (`OneShotLocation`, `NetworkProbe`, `ContactsTool.fetch` use background queues).
- EventKit objects are not Sendable; reminders are converted to value-type `ReminderRow` in the callback before being returned.
- Image scaling uses `UIGraphicsImageRenderer`, keeping the longest edge within `max_size` (default 1280, maximum 2048).

## iOS limitations

- **No API to read SMS / iMessage / call history** (`MessageUI` can write, not read). `phone_messages_compose` only prefills the system sheet.
- **No API to read Notes, WeChat, or other apps' data**. The only routes are "screenshot + `phone_photo_get` to inspect the image" or the user manually pasting into the clipboard.
- **The app must be connected to the hub**: the hub can send `tool_call` only to a phone that has sent `register_phone`. In the foreground or just after entering the background, the WebSocket
  remains available to receive calls; when iOS suspends the iPhone app, the hub first sends a silent push to wake it in the background and waits up to 20 seconds for connection (`hub.go`, `wakePhone`). Only the most recently registered device is woken; if it was woken within 30 seconds, skip the push but still wait 20 seconds. Hub push configuration is required.
  If waking fails, return an error asking the model to have the user open Persona and retry. The clipboard tools are never woken for: they answer that at once ("Foreground restrictions"). A call waits at most 2 minutes for the phone (a confirmed write 30 minutes, see "Confirmation flow"); timeout also returns an error.
- **Location outside the foreground needs Always**: with While Using, a push-woken `phone_location_current` usually gets no fix. Always is asked only after the owner agrees ("Location when Persona isn't open").
- **Clipboard reads trigger a system prompt**: when reading content copied in another app, iOS asks "Allow Paste?" and the user must allow it.
- **Photos access may be limited**: if the user grants only selected photos, `phone_photos_recent` returns only those.
- **Notifications can be sent only when the app has execution time**: delayed notifications are scheduled by the system and arrive on time, but the call itself must succeed, meaning the app is connected to the hub or can be woken.
- Returned content (including mail/photo metadata) enters Claude's context and is therefore given to the model for processing.
