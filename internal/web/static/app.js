/* Timeblaster companion app.
 *
 * Two rules shape this file:
 *
 *  1. The Raspberry Pi is the source of truth. The app renders state it is given
 *     and sends commands; it never keeps its own idea of what the device is
 *     doing. Closing the app changes nothing on the device.
 *  2. The WebSocket is the primary channel. HTTP is used for commands and for
 *     the initial load when the socket is unavailable, so the app degrades to
 *     "works but does not live-update" rather than to "broken".
 */
(function () {
  'use strict';

  var state = null;
  var sounds = [];
  var alarms = [];
  var ws = null;
  var wsBackoff = 1000;
  var clockTimer = null;
  // clockOffsetMs is the difference between the Pi's clock and the phone's, so
  // the displayed time ticks locally but stays anchored to the device.
  var clockOffsetMs = 0;
  var editing = null;
  var currentTab = 'home';
  // guideData is the last schedule fetched; guideChannel is the channel whose
  // listing is on screen. Both are plain data -- nothing about the channel
  // lineup is baked into this file. guideFetchedAt dates it, so Home and Watch
  // can show "on now" from it and know when it has gone stale.
  var guideData = null;
  var guideChannel = null;
  var guideFetchedAt = 0;
  var guideLoading = null;
  var guideLoadingHours = 0;
  // watchView is which list the Watch tab shows. It follows the MODE knob
  // until the viewer picks the other list, and follows it again when the knob
  // next moves.
  var watchView = null;
  var watchViewMode = null;
  // tvAudio is the TV sound output as the device last accepted it, shared by
  // the controls on Home, Watch and Settings.
  var tvAudio = 'hdmi';
  // The editor's two steppers.
  var edSnooze = 9;
  var edAutoStop = 15;
  var AUTOSTOP_STEPS = [1, 2, 3, 5, 10, 15, 20, 30, 45, 60];
  var SNOOZE_MAX = 30;
  // The daemon version this page first saw. The assets are compiled into the
  // binary, so a different version later means the code has been redeployed and
  // this page is stale. It is only a baseline from the first health response
  // onwards, which is why the button does not depend on it.
  var loadedVersion = null;

  var DAY_NAMES = ['S', 'M', 'T', 'W', 'T', 'F', 'S'];
  var DAY_FULL = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
  // "On now" on Home and Watch comes from the guide; this much of it is
  // fetched when the full guide has not been, and refetched once this old.
  var GUIDE_NOW_HOURS = 6;
  var GUIDE_FULL_HOURS = 48;
  var GUIDE_STALE_MS = 10 * 60 * 1000;

  function $(id) { return document.getElementById(id); }

  // --- HTTP ---------------------------------------------------------------

  function api(method, path, body) {
    var opts = { method: method, headers: {} };
    if (body !== undefined) {
      opts.headers['Content-Type'] = 'application/json';
      opts.body = JSON.stringify(body);
    }
    return fetch(path, opts).then(function (r) {
      if (r.status === 204) return null;
      return r.json().catch(function () { return null; }).then(function (data) {
        if (!r.ok) {
          var msg = (data && (data.error || data.message)) || ('HTTP ' + r.status);
          throw new Error(msg);
        }
        return data;
      });
    });
  }

  var toastTimer = null;
  function toast(msg, isError) {
    var el = $('toast');
    el.textContent = msg;
    el.className = 'toast' + (isError ? ' error' : '');
    el.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { el.hidden = true; }, 4000);
  }

  function fail(err) { toast(err.message || String(err), true); }

  // --- WebSocket ----------------------------------------------------------

  function connect() {
    var proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    try {
      ws = new WebSocket(proto + '//' + location.host + '/api/ws');
    } catch (e) {
      // The constructor itself can throw -- a blocked or malformed URL, or no
      // network at all. Without reporting it here the only path that arms the
      // offline overlay is onclose, which never fires because nothing opened.
      setConnected(false);
      scheduleReconnect();
      return;
    }

    ws.onopen = function () {
      wsBackoff = 1000;
      setConnected(true);
    };
    ws.onclose = function () {
      setConnected(false);
      scheduleReconnect();
    };
    ws.onerror = function () { /* onclose follows and handles it */ };
    ws.onmessage = function (ev) {
      var msg;
      try { msg = JSON.parse(ev.data); } catch (e) { return; }
      handleEvent(msg);
    };
  }

  function scheduleReconnect() {
    setTimeout(connect, wsBackoff);
    wsBackoff = Math.min(wsBackoff * 2, 20000);
  }

  // --- Reachability ---------------------------------------------------------

  // How long the socket may be down before the overlay appears.
  //
  // Two values, because the two situations look identical to the code and very
  // different to the user. Once a session has connected, a drop is usually a
  // reconnect that resolves in a second or two, and flashing a full-screen
  // panic over it would be worse than the blip. On a cold start that has never
  // connected, waiting is just an empty app with nothing to explain it.
  var OFFLINE_GRACE_MS = 8000;
  var OFFLINE_GRACE_FIRST_MS = 2500;

  var offlineTimer = null;
  var everConnected = false;
  var lastSeenAt = null;

  function setConnected(up) {
    var el = $('conn');
    el.className = 'conn' + (up ? ' up' : '');
    el.title = up ? 'Connected to the Timeblaster' : 'Reconnecting…';
    $('conn-text').textContent = up ? 'Connected' : 'Reconnecting';

    if (up) {
      everConnected = true;
      lastSeenAt = Date.now();
      clearOfflineTimer();
      hideOffline();
      return;
    }
    scheduleOffline();
  }

  function clearOfflineTimer() {
    if (offlineTimer !== null) { clearTimeout(offlineTimer); offlineTimer = null; }
  }

  function scheduleOffline() {
    if (offlineTimer !== null || !$('offline').hidden) return;
    // The browser already knows there is no network, so there is nothing to
    // wait for and no point pretending to reconnect.
    if (navigator.onLine === false) { showOffline(); return; }
    var wait = everConnected ? OFFLINE_GRACE_MS : OFFLINE_GRACE_FIRST_MS;
    offlineTimer = setTimeout(function () { offlineTimer = null; showOffline(); }, wait);
  }

  // powerAction is a shutdown or restart asked for from this app, and when:
  // the lost connection that follows is expected, and the overlay says so.
  var powerAction = null;

  function showOffline() {
    var asked = powerAction && Date.now() - powerAction.at < 10 * 60 * 1000;
    if (asked) {
      var restart = powerAction.kind === 'restart';
      $('offline-title').textContent = restart ? 'Restarting the Timeblaster' : 'The Timeblaster is shutting down';
      $('offline-body').textContent = restart
        ? 'It will be back in about a minute, and this app reconnects on its own.'
        : 'It is safe to unplug once the clock display goes dark. To turn it on again, unplug it and plug it back in.';
      $('offline-seen').hidden = true;
      $('offline').hidden = false;
      return;
    }
    $('offline-title').textContent = 'Can\u2019t reach the Timeblaster';
    $('offline-seen').hidden = lastSeenAt === null;
    if (lastSeenAt !== null) {
      $('offline-seen').textContent = 'Last reached at ' + formatTime(new Date(lastSeenAt));
    }
    // Said plainly rather than blamed on the device: from here the two are
    // indistinguishable, and the usual cause is simply being somewhere else.
    $('offline-body').textContent = navigator.onLine === false
      ? 'This device has no network connection.'
      : 'Check that you are on the same Wi-Fi network as the Timeblaster, and that it is powered on.';
    $('offline').hidden = false;
  }

  function hideOffline() {
    $('offline').hidden = true;
    powerAction = null; // back: whatever was asked for is done
  }

  // powerOff shuts the Timeblaster down or restarts it, once confirmed. It
  // happens at once -- there is no hold to time, as there is on the button.
  function powerOff(restart) {
    var question = restart
      ? 'Restart the Timeblaster now? The TV and the clock will be off for about a minute. Your alarms stay set.'
      : 'Shut down the Timeblaster now? Alarms will not ring until it is turned back on, by unplugging it and plugging it back in.';
    if (!confirm(question)) return;
    var kind = restart ? 'restart' : 'shutdown';
    api('POST', 'api/system/' + kind)
      .then(function () {
        powerAction = { kind: kind, at: Date.now() };
        toast(restart ? 'Restarting the Timeblaster' : 'Shutting down the Timeblaster');
      })
      .catch(fail);
  }

  // retryNow gives the user something to do rather than waiting out the backoff,
  // which by then may be twenty seconds long.
  function retryNow() {
    clearOfflineTimer();
    wsBackoff = 1000;
    try { if (ws) ws.close(); } catch (e) { /* already gone */ }
    connect();
    refresh().then(loadAlarms).catch(function () { /* the overlay stays up */ });
  }

  function handleEvent(msg) {
    switch (msg.type) {
      case 'state':
        applyState(msg.data);
        break;
      case 'alarm_started':
      case 'alarm_stopped':
      case 'alarm_snoozed':
      case 'alarms_changed':
        // Alarms changed from the clock or another phone: the list as well as
        // the snapshot, or a switch here shows something no longer true.
        refresh();
        loadAlarms();
        break;
      case 'channels_changed':
      case 'schedule_changed':
        // What is on now may have moved with them.
        refresh();
        loadGuide(false, true);
        break;
      case 'channel_changed':
      case 'volume_changed':
      case 'hardware_changed':
      case 'wifi_changed':
      case 'screen_changed':
        // Every change refetches the full snapshot. The device is one user and
        // a handful of fields; a correct, simple refresh beats incremental
        // patching that can drift out of step.
        refresh();
        break;
      case 'settings_changed':
        refresh();
        loadSettings();
        break;
      case 'firmware_changed':
        renderFirmware(msg.data);
        break;
    }
  }

  // --- State --------------------------------------------------------------

  function refresh() {
    return api('GET', 'api/state').then(applyState).catch(function () { /* the socket will retry */ });
  }

  function applyState(s) {
    if (!s) return;
    state = s;

    if (s.clock && s.clock.now) {
      clockOffsetMs = new Date(s.clock.now).getTime() - Date.now();
    }
    renderClock();
    renderRinging();
    renderHome();
    renderVolume();
    renderWatch();
    renderWiFi();
    if (currentTab === 'settings') renderSystem();
  }

  function deviceNow() { return new Date(Date.now() + clockOffsetMs); }

  function pad(n) { return n < 10 ? '0' + n : String(n); }

  function use24h() { return !!(state && state.clock && state.clock.clock_24h); }

  function formatTime(d, force24) {
    var use24 = force24 !== undefined ? force24 : use24h();
    var h = d.getHours(), m = pad(d.getMinutes());
    if (use24) return pad(h) + ':' + m;
    var suffix = h >= 12 ? 'PM' : 'AM';
    var h12 = h % 12 || 12;
    return h12 + ':' + m + ' ' + suffix;
  }

  // timeHTML is a time for a big display: the digits, with AM/PM set small
  // beside them rather than at the same size.
  function timeHTML(d) {
    var t = formatTime(d);
    var sp = t.indexOf(' ');
    if (sp < 0) return escapeHTML(t);
    return escapeHTML(t.slice(0, sp)) + '<span class="suffix">' + escapeHTML(t.slice(sp + 1)) + '</span>';
  }

  function hmDate(hour, minute) {
    var d = new Date();
    d.setHours(hour, minute, 0, 0);
    return d;
  }

  function renderClock() {
    var now = deviceNow();
    $('clock').innerHTML = timeHTML(now);
    if (!$('ringing').hidden) $('ringing-time').innerHTML = timeHTML(now);

    var tz = (state && state.clock && state.clock.timezone) || '';
    $('clock-sub').textContent = now.toLocaleDateString(undefined, {
      weekday: 'long', month: 'long', day: 'numeric'
    });
    $('clock-sub').title = tz;

    var next = state && state.alarms && state.alarms.next;
    if (next) {
      var at = new Date(next.at);
      $('next-alarm').textContent = describeWhen(at) + (next.label ? ' · ' + next.label : '');
      $('next-alarm-in').textContent = countdown(at);
    } else {
      $('next-alarm').textContent = 'No alarms scheduled';
      $('next-alarm-in').textContent = '';
    }

    // Progress bars and "on now" move on the minute, not every second.
    var minute = now.getMinutes();
    if (minute !== renderClock.lastMinute) {
      renderClock.lastMinute = minute;
      renderHome();
      renderWatch();
    }
  }

  function describeWhen(at) {
    var now = deviceNow();
    var mins = Math.round((at - now) / 60000);
    if (mins < 60) return 'In ' + Math.max(mins, 0) + ' min';
    if (at.toDateString() === now.toDateString()) return 'Today, ' + formatTime(at);
    var tomorrow = new Date(now.getTime() + 86400000);
    if (at.toDateString() === tomorrow.toDateString()) return 'Tomorrow, ' + formatTime(at);
    return DAY_FULL[at.getDay()] + ', ' + formatTime(at);
  }

  function countdown(at) {
    var mins = Math.max(0, Math.round((at - deviceNow()) / 60000));
    if (mins < 60) return 'in ' + mins + ' min';
    var h = Math.floor(mins / 60), m = mins % 60;
    if (h >= 24) return 'in ' + Math.floor(h / 24) + 'd ' + (h % 24) + 'h';
    return 'in ' + h + 'h ' + m + 'm';
  }

  // --- Ringing --------------------------------------------------------------

  function alarmByID(id) {
    for (var i = 0; i < alarms.length; i++) if (alarms[i].id === id) return alarms[i];
    return null;
  }

  function findSound(id) {
    for (var i = 0; i < sounds.length; i++) if (sounds[i].id === id) return sounds[i];
    return null;
  }

  // soundName names a sound for display. An alarm with no sound of its own
  // uses the default, shown by name when the default is a sound that exists.
  function soundName(id) {
    if (!id) {
      var def = findSound(savedSettings && savedSettings.default_sound_id);
      return def ? def.name : 'Default sound';
    }
    var s = findSound(id);
    return s ? s.name : id;
  }

  function renderRinging() {
    var active = state && state.alarms && state.alarms.active;
    var ringing = !!active && active.state === 'ringing';
    var snoozed = !!active && active.state === 'snoozed';

    $('ringing').hidden = !ringing;
    $('snoozed').hidden = !snoozed;

    if (snoozed) {
      $('snoozed-label').textContent = 'Snoozed' +
        (active.snooze_until ? ' until ' + formatTime(new Date(active.snooze_until)) : '') +
        (active.label ? ' · ' + active.label : '');
    }
    if (!ringing) return;

    $('ringing-time').innerHTML = timeHTML(deviceNow());
    $('ringing-label').textContent = active.label || 'Alarm';
    $('ringing-sub').textContent = soundName(active.sound_id) +
      (active.auto_stop_at ? ' · stops ringing at ' + formatTime(new Date(active.auto_stop_at)) : '');

    var a = alarmByID(active.alarm_id);
    var snoozeMin = a ? a.snooze_minutes : null;
    // An alarm with snooze set to zero cannot be snoozed; offering the button
    // would only produce an error at the worst possible moment.
    $('btn-snooze').hidden = snoozeMin === 0;
    $('btn-snooze').textContent = snoozeMin ? 'Snooze ' + snoozeMin + ' min' : 'Snooze';
  }

  // --- Home -------------------------------------------------------------------

  function screenInfo() { return (state && state.screen) || {}; }

  function renderHome() {
    if (!state) return;
    var scr = screenInfo();
    var mode = scr.mode || 'tv';
    var showing = scr.showing || {};
    var num = showing.number || (state.media && state.media.current_channel) || '';
    var name = showing.name || (state.media && state.media.current_channel_name) || '';

    $('now-sound').textContent = 'Sound: ' + (tvAudio === 'speaker' ? 'Clock' : 'HDMI');
    $('quick-sound-label').textContent = tvAudio === 'speaker' ? 'Sound: Clock' : 'Sound: HDMI';
    $('btn-quick-standby').disabled = mode !== 'tv';

    var badge = (scr.title || 'TV').toUpperCase();
    var prog = null, next = null;

    if (mode === 'ambience') {
      $('now-badge').textContent = badge + (num ? ' · ' + num : '');
      $('now-channel').textContent = 'Ambience';
      $('now-title').textContent = name || (num ? 'Ambience ' + num : 'Nothing playing');
      $('now-times').textContent = '';
      $('now-next').textContent = 'Looping videos. Turn the CHANNEL knob to change.';
    } else if (!num) {
      $('now-badge').textContent = badge;
      $('now-channel').textContent = '';
      $('now-title').textContent = 'Standby image';
      $('now-times').textContent = '';
      $('now-next').textContent = 'Turn the CHANNEL knob, or pick a channel in Watch.';
    } else {
      $('now-badge').textContent = badge + ' · CH ' + num;
      var pn = programsAround(num);
      prog = pn.now; next = pn.next;
      $('now-channel').textContent = name + (prog && prog.subTitle ? ' · ' + prog.subTitle : '');
      $('now-title').textContent = prog ? (prog.title || 'Untitled') : name;
      $('now-times').textContent = prog
        ? formatTime(new Date(prog.start)) + ' – ' + formatTime(new Date(prog.stop)) : '';
      $('now-next').textContent = next
        ? 'Next: ' + (next.title || 'Untitled') + ' · ' + formatTime(new Date(next.start))
        : (prog ? '' : 'Listings are loading…');
    }

    $('now-progress-wrap').hidden = !prog;
    if (prog) $('now-progress').style.width = progressPercent(prog) + '%';
    setNowArt(mode === 'ambience' ? null : prog);
    renderStrip();
  }

  // --- Home: the row of cards -------------------------------------------------
  //
  // The TV's card first, then each other channel's program on now, then the
  // films, marathons and featured shows coming up: the cards the TV's standby
  // screen shows, from the same daemon code, so the two always agree.
  var highlights = [];
  var highlightsAt = 0;
  var stripSignature = '';

  function loadHighlights() {
    return api('GET', 'api/highlights').then(function (d) {
      highlights = (d && d.cards) || [];
      highlightsAt = Date.now();
      renderStrip();
    }).catch(function () { /* the TV's card still shows on its own */ });
  }

  function highlightsStale() { return Date.now() - highlightsAt > 60000; }

  function timeLeftText(ms) {
    var m = Math.max(1, Math.ceil(ms / 60000));
    if (m < 60) return m + ' min left';
    return Math.floor(m / 60) + 'h' + (m % 60 ? ' ' + (m % 60) + 'm' : '') + ' left';
  }

  function artworkURL(src) { return 'api/artwork?src=' + encodeURIComponent(src); }

  // stripCard builds one card, in the TV card's shape.
  function stripCard(c, nowMs) {
    var card = document.createElement('div');
    card.className = 'card now-card strip-card';
    var art = document.createElement('div');
    art.className = 'now-art';
    var kind = c.still ? 'still' : (c.poster ? 'poster' : '');
    if (kind) {
      art.classList.add('art-' + kind);
      var bg = document.createElement('div');
      bg.className = 'now-art-bg';
      bg.style.backgroundImage = 'url("' + artworkURL(c.still || c.poster) + '")';
      art.appendChild(bg);
      if (kind === 'poster') {
        var img = document.createElement('img');
        img.className = 'now-poster';
        img.alt = '';
        img.src = artworkURL(c.poster);
        art.appendChild(img);
      }
    }
    var badge = document.createElement('span');
    badge.className = 'badge ' + (c.live ? 'live' : 'accent');
    var marathon = c.kind === 'MARATHON';
    badge.textContent = c.live
      ? 'ON NOW · CH ' + c.channel + (marathon ? ' · MARATHON' : '')
      : 'LATER' + (c.kind ? ' · ' + c.kind : '');
    art.appendChild(badge);
    var chan = document.createElement('div');
    chan.className = 'now-channel';
    chan.textContent = c.live ? (c.channel_name || 'Channel ' + c.channel)
      : 'Ch ' + c.channel + (c.channel_name ? ' · ' + c.channel_name : '');
    art.appendChild(chan);
    card.appendChild(art);

    var start = new Date(c.start).getTime(), stop = new Date(c.stop).getTime();
    var right = c.live ? timeLeftText(stop - nowMs) : (c.when || '');
    var body = document.createElement('div');
    body.className = 'now-body';
    body.innerHTML =
      '<div class="now-row"><div class="now-title">' + escapeHTML(c.title || 'Untitled') + '</div>' +
      '<div class="small muted nowrap">' + escapeHTML(right) + '</div></div>' +
      (c.live && stop > start
        ? '<div class="progress"><div class="progress-fill" style="width:' +
          Math.max(0, Math.min(100, (nowMs - start) / (stop - start) * 100)) + '%"></div></div>' : '') +
      (c.meta ? '<div class="small muted">' + escapeHTML(c.meta) + '</div>' : '') +
      (!c.live && c.genre ? '<div class="small muted">' + escapeHTML(c.genre) + '</div>' : '') +
      '<div class="strip-hint">' + (c.live && !marathon ? 'Tap to watch on the TV' : 'Tap to see it in the Guide') + '</div>';
    card.appendChild(body);

    card.addEventListener('click', function () {
      // A marathon opens the Guide on its channel, at the film on now or the
      // one it starts with. Anything else on now tunes the TV to it.
      if (c.live && !marathon) {
        api('POST', 'api/channels/select', { number: c.channel })
          .then(function () {
            toast('Channel ' + c.channel);
            $('now-strip').scrollTo({ left: 0, behavior: 'smooth' });
            return refresh();
          })
          .then(loadHighlights)
          .catch(fail);
      } else {
        guideChannel = c.channel;
        guideTarget = new Date(c.start).getTime();
        selectTab('guide');
      }
    });
    return card;
  }

  // renderStrip lays out the row behind the TV's card. The channel on the TV
  // is left out: the TV's card is already that. It rebuilds only when what it
  // would show changes, so a swipe in progress is not disturbed, and keeps the
  // card that was in view.
  function renderStrip() {
    var strip = $('now-strip'), dots = $('now-dots');
    if (!strip) return;
    var scr = screenInfo();
    var onTV = (scr.mode || 'tv') === 'tv' ? (state && state.media && state.media.current_channel) : null;
    var nowMs = deviceNow().getTime();
    var cards = highlights.filter(function (c) { return !(c.live && c.channel === onTV); });
    var signature = (onTV || '') + '|' + Math.floor(nowMs / 60000) + '|' +
      cards.map(function (c) { return c.channel + '@' + c.start; }).join(',');
    if (signature === stripSignature) return;
    stripSignature = signature;

    var width = strip.firstElementChild ? strip.firstElementChild.offsetWidth + 12 : 0;
    var at = width ? Math.round(strip.scrollLeft / width) : 0;
    var keyAt = at > 0 && strip.children[at] ? strip.children[at].dataset.key : '';

    Array.prototype.slice.call(strip.querySelectorAll('.strip-card')).forEach(function (n) { n.remove(); });
    var keep = 0;
    cards.forEach(function (c, i) {
      var card = stripCard(c, nowMs);
      card.dataset.key = c.channel + '@' + c.start;
      if (card.dataset.key === keyAt) keep = i + 1;
      strip.appendChild(card);
    });
    if (width) strip.scrollLeft = keep * width;

    var kinds = ['tv'].concat(cards.map(function (c) { return c.live ? 'live' : 'later'; }));
    dots.innerHTML = kinds.length > 1
      ? kinds.map(function (k) { return '<span class="' + k + '"></span>'; }).join('') : '';
    markStripDot();
  }

  function markStripDot() {
    var strip = $('now-strip'), dots = $('now-dots');
    var first = strip.firstElementChild;
    if (!first) return;
    var i = Math.round(strip.scrollLeft / (first.offsetWidth + 12));
    Array.prototype.forEach.call(dots.children, function (d, k) { d.classList.toggle('on', k === i); });
  }

  // The banner's artwork: the episode's still if the guide has one, else its
  // poster, else the plain gradient. Each image is loaded before it is shown,
  // so a slow or missing one never leaves the banner blank.
  var nowArtKey = '';

  function setNowArt(prog) {
    var choices = [];
    if (prog && prog.still) choices.push({ kind: 'still', src: prog.still });
    if (prog && prog.poster) choices.push({ kind: 'poster', src: prog.poster });
    var key = choices.map(function (c) { return c.src; }).join('|');
    if (key === nowArtKey) return;
    nowArtKey = key;
    tryNowArt(key, choices);
  }

  function tryNowArt(key, choices) {
    if (!choices.length) { showNowArt('', ''); return; }
    var c = choices[0];
    var url = 'api/artwork?src=' + encodeURIComponent(c.src);
    var img = new Image();
    img.onload = function () { if (nowArtKey === key) showNowArt(c.kind, url); };
    img.onerror = function () { if (nowArtKey === key) tryNowArt(key, choices.slice(1)); };
    img.src = url;
  }

  function showNowArt(kind, url) {
    var art = $('now-art');
    art.classList.toggle('art-still', kind === 'still');
    art.classList.toggle('art-poster', kind === 'poster');
    $('now-art-bg').style.backgroundImage = kind ? 'url("' + url + '")' : '';
    var poster = $('now-poster');
    poster.hidden = kind !== 'poster';
    if (kind === 'poster') poster.src = url; else poster.removeAttribute('src');
  }

  function progressPercent(p) {
    var start = new Date(p.start).getTime(), stop = new Date(p.stop).getTime();
    var now = deviceNow().getTime();
    if (stop <= start) return 0;
    return Math.max(0, Math.min(100, (now - start) / (stop - start) * 100));
  }

  // programsAround finds what is on a channel now, and what follows, from
  // whatever guide has been fetched. Both are null when nothing is known.
  function programsAround(number) {
    var out = { now: null, next: null };
    var chans = (guideData && guideData.channels) || [];
    var chan = null;
    for (var i = 0; i < chans.length; i++) if (chans[i].number === number) chan = chans[i];
    if (!chan) return out;
    var nowMs = deviceNow().getTime();
    var progs = chan.programs || [];
    for (var j = 0; j < progs.length; j++) {
      var s = new Date(progs[j].start).getTime(), e = new Date(progs[j].stop).getTime();
      if (nowMs >= s && nowMs < e) { out.now = progs[j]; out.next = progs[j + 1] || null; break; }
      if (s > nowMs) { out.next = progs[j]; break; }
    }
    return out;
  }

  // --- Alarms -------------------------------------------------------------

  function renderVolume() {
    if (!state || !state.audio) return;
    var pct = state.audio.volume_percent;
    $('volume-readout').textContent = pct + '%';
    $('volume-bar').style.width = Math.max(0, Math.min(100, pct)) + '%';
    $('volume-hint').textContent = state.audio.volume_authoritative
      ? 'Set by the VOLUME knob on the Timeblaster.'
      : 'Starting value; the VOLUME knob takes over as soon as it is moved.';
  }

  function renderAlarms() {
    var list = $('alarm-list');
    list.innerHTML = '';

    if (!alarms.length) {
      list.appendChild(emptyRow('No alarms yet. Tap + to add one.'));
      return;
    }

    alarms.forEach(function (a) {
      var card = document.createElement('div');
      card.className = 'card alarm' + (a.enabled ? '' : ' off');

      var top = document.createElement('div');
      top.className = 'alarm-top';
      var time = document.createElement('div');
      time.className = 'alarm-time';
      time.innerHTML = timeHTML(hmDate(a.hour, a.minute));
      top.appendChild(time);

      var sw = document.createElement('label');
      sw.className = 'switch';
      var cb = document.createElement('input');
      cb.type = 'checkbox';
      cb.checked = !!a.enabled;
      cb.setAttribute('aria-label', 'Alarm on');
      // The switch toggles the alarm; it must not also open the editor.
      sw.addEventListener('click', function (e) { e.stopPropagation(); });
      cb.addEventListener('change', function () {
        api('POST', 'api/alarms/' + a.id + '/enabled', { enabled: cb.checked })
          .then(loadAlarms)
          .then(refresh)
          .catch(function (e) { cb.checked = !cb.checked; fail(e); });
      });
      sw.appendChild(cb);
      sw.appendChild(document.createElement('span'));
      top.appendChild(sw);
      card.appendChild(top);

      var meta = document.createElement('div');
      meta.className = 'alarm-meta';
      var summary = soundName(a.sound_id) + ' · ' +
        (a.snooze_minutes ? 'snooze ' + a.snooze_minutes + ' min' : 'no snooze');
      meta.innerHTML = '<span class="strong">' + escapeHTML(a.label || 'Alarm') + '</span>' +
        '<span class="muted">' + escapeHTML(a.repeat_days ? summary : a.repeat_label + ' · ' + summary) + '</span>';
      card.appendChild(meta);

      if (a.repeat_days) {
        var days = document.createElement('div');
        days.className = 'alarm-days';
        DAY_NAMES.forEach(function (n, i) {
          var d = document.createElement('span');
          d.className = 'alarm-day' + ((a.repeat_days & (1 << i)) ? ' on' : '');
          d.textContent = n;
          days.appendChild(d);
        });
        card.appendChild(days);
      }

      card.addEventListener('click', function () { openEditor(a); });
      list.appendChild(card);
    });
  }

  function loadAlarms() {
    return api('GET', 'api/alarms').then(function (d) {
      alarms = (d && d.alarms) || [];
      renderAlarms();
      renderRinging();
    }).catch(fail);
  }

  // The alarm model stores an hour of 0-23 whatever the user's preference. The
  // editor shows whichever form matches the setting and converts at the edges,
  // so the two never disagree about what "7" means.
  function setEditorTime(hour24, minute) {
    // A time input's value is always 24-hour HH:MM regardless of how the
    // platform chooses to display it.
    $('ed-time').value = pad(hour24) + ':' + pad(minute);
  }

  // editorTime reads the chosen time, or reports why it cannot.
  //
  // The native picker cannot produce an impossible time, but the field can be
  // left empty, and a browser without time-input support falls back to a plain
  // text box that accepts anything. Defaulting to an hour nobody chose is the
  // one failure an alarm clock cannot have, and a silent default is
  // indistinguishable from it having worked.
  function editorTime() {
    var raw = String($('ed-time').value).trim();
    var m = /^(\d{1,2}):(\d{2})$/.exec(raw);
    if (!m) {
      return { field: 'ed-time', error: 'Choose a time for the alarm.' };
    }
    var hour = parseInt(m[1], 10);
    var minute = parseInt(m[2], 10);
    if (hour > 23 || minute > 59) {
      return { field: 'ed-time', error: 'That is not a valid time.' };
    }
    return { hour: hour, minute: minute };
  }

  function renderSteppers() {
    $('ed-snooze-value').textContent = edSnooze ? edSnooze + ' min' : 'Off';
    $('ed-snooze-dec').disabled = edSnooze <= 0;
    $('ed-snooze-inc').disabled = edSnooze >= SNOOZE_MAX;
    $('ed-autostop-value').textContent = edAutoStop + ' min';
    $('ed-autostop-dec').disabled = edAutoStop <= AUTOSTOP_STEPS[0];
    $('ed-autostop-inc').disabled = edAutoStop >= AUTOSTOP_STEPS[AUTOSTOP_STEPS.length - 1];
  }

  // stepAutoStop moves to the next sensible value either way. An alarm saved
  // from the old slider may hold a value between the steps; it moves to the
  // nearest step in the direction pressed rather than jumping past it.
  function stepAutoStop(dir) {
    var i;
    if (dir > 0) {
      for (i = 0; i < AUTOSTOP_STEPS.length; i++) {
        if (AUTOSTOP_STEPS[i] > edAutoStop) { edAutoStop = AUTOSTOP_STEPS[i]; break; }
      }
    } else {
      for (i = AUTOSTOP_STEPS.length - 1; i >= 0; i--) {
        if (AUTOSTOP_STEPS[i] < edAutoStop) { edAutoStop = AUTOSTOP_STEPS[i]; break; }
      }
    }
    renderSteppers();
  }

  // The page behind the editor sheet must not scroll. overflow: hidden on the
  // body is not enough on iOS, which scrolls the page anyway when the sheet
  // has nothing of its own to scroll; pinning the body in place, offset by
  // where it was scrolled to, is. Closing puts it back where it was.
  var lockedScrollY = null;

  function lockPageScroll() {
    if (lockedScrollY !== null) return;
    lockedScrollY = window.scrollY;
    var b = document.body.style;
    b.position = 'fixed';
    b.top = -lockedScrollY + 'px';
    b.left = '0';
    b.right = '0';
  }

  function unlockPageScroll() {
    if (lockedScrollY === null) return;
    var b = document.body.style;
    b.position = b.top = b.left = b.right = '';
    window.scrollTo(0, lockedScrollY);
    lockedScrollY = null;
  }

  function openEditor(a) {
    editing = a || null;
    $('editor-title').textContent = a ? 'Edit alarm' : 'New alarm';
    setEditorTime(a ? a.hour : 7, a ? a.minute : 0);
    $('ed-time').classList.remove('invalid');
    $('ed-label').value = a ? (a.label || '') : '';
    edSnooze = a ? a.snooze_minutes : 9;
    edAutoStop = a ? a.auto_stop_minutes : 15;
    renderSteppers();
    $('ed-delete').hidden = !a;

    var mask = a ? a.repeat_days : 0;
    var days = $('ed-days');
    days.innerHTML = '';
    DAY_NAMES.forEach(function (name, i) {
      var b = document.createElement('button');
      b.type = 'button';
      b.className = 'day' + ((mask & (1 << i)) ? ' on' : '');
      b.textContent = name;
      b.setAttribute('aria-label', DAY_FULL[i]);
      b.dataset.bit = String(1 << i);
      b.addEventListener('click', function () { b.classList.toggle('on'); });
      days.appendChild(b);
    });

    fillSoundSelect($('ed-sound'), a ? a.sound_id : '');
    $('editor').hidden = false;
    lockPageScroll();
  }

  function closeEditor() {
    if (!$('editor').hidden) unlockPageScroll();
    $('editor').hidden = true;
    editing = null;
    stopPreview(); // a preview started from the editor goes with it
  }

  function saveAlarm() {
    var time = editorTime();
    if (time.error) {
      var bad = $(time.field);
      bad.classList.add('invalid');
      bad.focus();
      if (bad.select) bad.select();
      toast(time.error);
      return;
    }

    var mask = 0;
    Array.prototype.forEach.call($('ed-days').children, function (b) {
      if (b.classList.contains('on')) mask |= parseInt(b.dataset.bit, 10);
    });

    var body = {
      hour: time.hour,
      minute: time.minute,
      label: $('ed-label').value,
      repeat_days: mask,
      sound_id: $('ed-sound').value,
      snooze_minutes: edSnooze,
      auto_stop_minutes: edAutoStop
    };
    if (!editing) body.enabled = true;

    var req = editing
      ? api('PUT', 'api/alarms/' + editing.id, body)
      : api('POST', 'api/alarms', body);

    req.then(function () {
      closeEditor();
      toast('Alarm saved');
      return loadAlarms();
    }).then(refresh).catch(fail);
  }

  function deleteAlarm() {
    if (!editing) return;
    if (!confirm('Delete this alarm?')) return;
    api('DELETE', 'api/alarms/' + editing.id).then(function () {
      closeEditor();
      toast('Alarm deleted');
      return loadAlarms();
    }).then(refresh).catch(fail);
  }

  // A preview plays on the alarm speaker. While one does, its play button
  // becomes a stop button; previewing is the sound playing, or null. The
  // device stops a preview on its own after a minute or when the sound ends,
  // so the app checks while one plays and puts the play button back.
  var previewing = null;
  var previewPoll = null;
  var PLAY_ICON = '<svg viewBox="0 0 24 24" width="14" height="14"><path class="fill" d="M7 4v16l13-8z"></path></svg>';
  var STOP_ICON = '<svg viewBox="0 0 24 24" width="14" height="14"><rect class="fill" x="6" y="6" width="12" height="12" rx="2"></rect></svg>';

  // previewID is the sound a preview of id plays: an empty id, "the default
  // sound", resolves to it.
  function previewID(id) {
    return id || (savedSettings && savedSettings.default_sound_id) || (sounds[0] && sounds[0].id) || '';
  }

  function previewSound(id) {
    id = previewID(id);
    if (!id) { toast('There are no alarm sounds to preview.'); return; }
    api('POST', 'api/sounds/' + encodeURIComponent(id) + '/preview')
      .then(function () {
        setPreviewing(id);
        toast('Playing ' + soundName(id) + ' on the alarm speaker');
      })
      .catch(fail);
  }

  function stopPreview() {
    if (previewing === null) return;
    setPreviewing(null);
    api('POST', 'api/sounds/preview/stop').catch(fail);
  }

  // togglePreview is what a preview button does: play, or stop what it is
  // already playing.
  function togglePreview(id) {
    if (previewing !== null && previewing === previewID(id)) stopPreview();
    else previewSound(id);
  }

  function setPreviewing(id) {
    previewing = id;
    clearInterval(previewPoll);
    previewPoll = null;
    if (id !== null) {
      var started = Date.now();
      previewPoll = setInterval(function () {
        // A preview lasts a minute at most; stop asking well after that.
        if (Date.now() - started > 90000) { setPreviewing(null); return; }
        api('GET', 'api/state').then(function (s) {
          if (previewing !== null && !(s && s.audio && s.audio.playing)) setPreviewing(null);
        }).catch(function () { /* try again next time */ });
      }, 1000);
    }
    renderPreviewButtons();
  }

  // renderPreviewButtons shows play or stop on each preview button: the
  // editor's, for the sound it has chosen, and each in the Settings list.
  function renderPreviewButtons() {
    var ed = $('ed-preview');
    if (ed) setPreviewButton(ed, previewing !== null && previewing === previewID($('ed-sound').value), 'sound');
    Array.prototype.forEach.call(document.querySelectorAll('#sound-list [data-sound]'), function (b) {
      setPreviewButton(b, b.dataset.sound === previewing, b.dataset.name);
    });
  }

  function setPreviewButton(btn, playing, name) {
    btn.innerHTML = playing ? STOP_ICON : PLAY_ICON;
    btn.classList.toggle('playing', playing);
    btn.setAttribute('aria-label', (playing ? 'Stop ' : 'Play ') + name);
  }

  // --- Watch --------------------------------------------------------------

  // The Watch tab shows either list, but the MODE knob decides what the
  // television is doing; the app cannot change mode. TV channels can be chosen
  // from here only while the television is in TV or Guide mode, and the
  // ambience folders are chosen with the CHANNEL knob alone.
  function renderWatch() {
    if (!state) return;
    var scr = screenInfo();
    var mode = scr.mode || 'tv';

    // Follow the knob whenever it moves; otherwise keep the viewer's choice.
    if (watchViewMode !== mode) {
      watchViewMode = mode;
      watchView = mode === 'ambience' ? 'ambience' : 'tv';
    }
    Array.prototype.forEach.call($('watch-seg').children, function (b) {
      b.classList.toggle('on', b.dataset.view === watchView);
    });

    $('tv-mode').innerHTML = 'The MODE knob has the TV on <b>' + escapeHTML(scr.title || 'TV') + '</b>';
    $('btn-clear-channel').hidden = mode !== 'tv';

    var list = $('channel-list');
    list.innerHTML = '';
    if (watchView === 'ambience') {
      renderAmbience(list, scr, mode === 'ambience');
    } else {
      renderTVChannels(list, mode);
    }
  }

  function renderTVChannels(list, mode) {
    var tunable = mode === 'tv' || mode === 'guide';
    if (!tunable) {
      $('tv-hint').textContent = 'Turn the MODE knob to TV to choose a channel here.';
    } else {
      $('tv-hint').textContent = (mode === 'guide'
        ? 'The guide is on. The channel you choose plays in its corner. '
        : '') +
        'The CHANNEL knob is in charge: a choice here holds until the knob is next moved.';
    }

    var channels = (state && state.channels) || [];
    var current = state && state.media && state.media.current_channel;

    if (!channels.length) {
      list.appendChild(emptyRow((state && state.media && state.media.ersatztv_reachable)
        ? 'ErsatzTV has no channels configured yet.'
        : 'ErsatzTV is not reachable.'));
      return;
    }

    channels.forEach(function (c) {
      var on = tunable && c.number === current;
      var pn = programsAround(c.number);
      var sub = pn.now
        ? (pn.now.title || 'Untitled') + ' · until ' + formatTime(new Date(pn.now.stop))
        : (pn.next ? 'Next: ' + (pn.next.title || 'Untitled') + ' at ' + formatTime(new Date(pn.next.start)) : '');
      list.appendChild(withPoster(channelRow(c.number, c.name || ('Channel ' + c.number), sub, on, tunable, function () {
        api('POST', 'api/channels/select', { number: c.number })
          .then(function () { toast('Channel ' + c.number); return refresh(); })
          .catch(fail);
      }), pn.now && pn.now.poster));
    });
  }

  // renderAmbience lists the ambience folders. They are chosen with the channel
  // knob only: the list is for seeing what is there and what is playing.
  function renderAmbience(list, scr, active) {
    var channels = scr.ambience_channels || [];
    var playing = active && scr.showing && scr.showing.number;
    var dir = scr.ambience_dir || 'the ambient folder';

    if (!channels.length) {
      $('tv-hint').textContent = '';
      list.appendChild(emptyRow('No ambience videos yet. Copy them into numbered folders: ' +
        dir + '/ch1, ' + dir + '/ch2, and so on.'));
      return;
    }
    $('tv-hint').textContent = (active
      ? 'Tap one to play it. The CHANNEL knob is in charge: a choice here holds until the knob is next moved. '
      : 'Turn the MODE knob to Ambience to play these. ') +
      'Add more as numbered folders in ' + dir + '.';

    // Tappable only while ambience is on screen: the mode knob chooses the mode.
    channels.forEach(function (c) {
      var sub = c.shuffle ? 'Shuffled videos' : 'Looping videos';
      list.appendChild(channelRow(String(c.number), c.name || ('Ambience ' + c.number), sub,
        String(c.number) === playing, active, function () {
          api('POST', 'api/ambience/select', { number: c.number })
            .then(function () { toast(c.name || ('Ambience ' + c.number)); return refresh(); })
            .catch(fail);
        }));
    });
  }

  function channelRow(number, name, sub, selected, tappable, onTap) {
    var row = document.createElement('div');
    row.className = 'channel' + (selected ? ' selected' : '') + (tappable ? ' tappable' : '');
    row.innerHTML =
      '<div class="channel-num">' + escapeHTML(number) + '</div>' +
      '<div class="channel-text"><div class="channel-name">' + escapeHTML(name) + '</div>' +
      (sub ? '<div class="channel-sub">' + escapeHTML(sub) + '</div>' : '') + '</div>' +
      (selected ? '<span class="on-pill">On TV</span>' : '');
    if (tappable && onTap) row.addEventListener('click', onTap);
    return row;
  }

  // withPoster shows the poster of what a channel has on now in place of its
  // number block, with the number as a badge on the poster's corner. A row
  // with no poster, or one that will not load, keeps the plain number block.
  function withPoster(row, poster) {
    if (!poster) return row;
    var num = row.querySelector('.channel-num');
    var art = document.createElement('div');
    art.className = 'channel-art';
    var img = document.createElement('img');
    img.alt = '';
    img.addEventListener('error', function () {
      if (art.parentNode) art.parentNode.replaceChild(num, art);
    });
    img.src = 'api/artwork?src=' + encodeURIComponent(poster);
    art.appendChild(img);
    row.replaceChild(art, num);
    art.appendChild(num);
    return row;
  }

  function renderTVAudio() {
    ['watch-audio', 'set-tv-audio'].forEach(function (id) {
      Array.prototype.forEach.call($(id).children, function (b) {
        b.classList.toggle('on', b.dataset.audio === tvAudio);
      });
    });
    renderHome();
  }

  function chooseTVAudio(value) {
    if (value !== 'hdmi' && value !== 'speaker') return;
    if (value === tvAudio) return;
    tvAudio = value;
    renderTVAudio();
    saveSettings(false);
  }

  // --- TV guide -------------------------------------------------------------

  // The guide is built entirely from what the server sends. Channels, their
  // numbers and their names all arrive as data, so adding a channel in ErsatzTV
  // makes it appear here with no change to this file.

  // loadGuide fetches the schedule. The Guide tab asks for two days; Home and
  // Watch only need what is on now, so quietly ask for a few hours unless the
  // full guide is already loaded.
  function loadGuide(force, quiet) {
    var full = !quiet || (guideData && guideData.hours >= GUIDE_FULL_HOURS);
    var hours = full ? GUIDE_FULL_HOURS : GUIDE_NOW_HOURS;
    var list = $('guide-list');
    if (!quiet && (force || !guideData || guideData.hours < GUIDE_FULL_HOURS)) {
      list.innerHTML = '<div class="empty">Loading the schedule…</div>';
    }
    // A fetch already under way is reused only if it asks for enough: a quiet
    // few hours for Home must not stand in for the two days the Guide needs.
    if (guideLoading && !force && guideLoadingHours >= hours) return guideLoading;
    guideLoadingHours = hours;
    var fetching = api('GET', 'api/guide?hours=' + hours)
      .then(function (g) {
        if (g) g.hours = hours;
        guideData = g;
        guideFetchedAt = Date.now();
        renderGuide();
        renderHome();
        renderWatch();
      })
      .catch(function (e) {
        if (quiet) return;
        list.innerHTML = '';
        list.appendChild(emptyRow('Could not load the guide: ' + e.message));
      })
      .then(function () {
        // Only the latest fetch clears the marker; an older, smaller one that
        // finishes late must not make a newer one look done.
        if (guideLoading === fetching) { guideLoading = null; guideLoadingHours = 0; }
      });
    guideLoading = fetching;
    return fetching;
  }

  function guideIsStale() { return !guideData || Date.now() - guideFetchedAt > GUIDE_STALE_MS; }

  function renderGuide() {
    var chips = $('guide-channels');
    var list = $('guide-list');
    if (!guideData || guideData.hours < GUIDE_FULL_HOURS) return;
    chips.innerHTML = '';
    list.innerHTML = '';

    var channels = (guideData && guideData.channels) || [];
    if (!channels.length) {
      $('guide-hint').textContent = '';
      list.appendChild(emptyRow('ErsatzTV has no channels configured yet.'));
      return;
    }

    // Default to whatever is on the television, so opening the guide answers
    // "what am I watching" without a tap.
    var current = state && state.media && state.media.current_channel;
    var known = function (n) { return channels.some(function (c) { return c.number === n; }); };
    if (!guideChannel || !known(guideChannel)) {
      guideChannel = (current && known(current)) ? current : channels[0].number;
    }

    channels.forEach(function (c) {
      var chip = document.createElement('button');
      chip.className = 'chip' + (c.number === guideChannel ? ' active' : '');
      chip.textContent = c.number + (c.name ? ' ' + c.name : '');
      chip.addEventListener('click', function () { guideChannel = c.number; renderGuide(); scrollGuideToNow(); });
      chips.appendChild(chip);
    });

    // Keep the chosen channel's chip in view: a Later card, or the TV, can
    // choose one that is off the end of the row.
    var active = chips.querySelector('.chip.active');
    if (active && chips.clientWidth) {
      var left = active.offsetLeft - chips.offsetLeft, right = left + active.offsetWidth;
      if (left < chips.scrollLeft + 20 || right > chips.scrollLeft + chips.clientWidth - 20) {
        chips.scrollLeft = left - 20;
      }
    }

    var chan = channels.filter(function (c) { return c.number === guideChannel; })[0];
    var progs = (chan && chan.programs) || [];
    if (!progs.length) {
      $('guide-hint').textContent = '';
      // A channel with no playout is still listed, with nothing scheduled.
      // Saying so beats leaving it out and looking broken.
      list.appendChild(emptyRow('Nothing is scheduled on this channel.'));
      return;
    }
    $('guide-hint').textContent = (chan.name || 'Channel ' + chan.number) + ' · tap a program to tune';

    var mode = screenInfo().mode || 'tv';
    var watching = (mode === 'tv' || mode === 'guide') && current === guideChannel;
    var nowMs = deviceNow().getTime();
    var lastDay = '';
    var html = '';
    progs.forEach(function (p) {
      var start = new Date(p.start);
      var stop = new Date(p.stop);
      // Finished programs are history, not a guide.
      if (stop.getTime() <= nowMs) return;
      var day = dayLabel(start, nowMs);
      var on = nowMs >= start.getTime() && nowMs < stop.getTime();
      if (on) day = dayLabel(new Date(nowMs), nowMs);
      if (day !== lastDay) {
        html += '<div class="guide-day">' + escapeHTML(day) + '</div>';
        lastDay = day;
      }
      html += '<div class="guide-row' + (on ? ' now' : '') + '" data-start="' + start.getTime() + '">' +
        '<div class="guide-time">' + escapeHTML(formatTime(start)) +
        (on ? '<span class="guide-badge">NOW</span>' : '') + '</div>' +
        '<div class="guide-body">' +
        '<div class="guide-title">' + escapeHTML(p.title || 'Untitled') + '</div>' +
        (p.subTitle ? '<div class="guide-sub">' + escapeHTML(p.subTitle) + '</div>' : '') +
        // In full for what is on now; two lines for the rest, so 48 hours of
        // listings stays a list rather than a wall of synopses.
        (p.description ? '<div class="guide-desc">' + escapeHTML(p.description) + '</div>' : '') +
        (on ? '<div class="guide-now-extra">' +
          '<div class="guide-left"><div class="progress"><div class="progress-fill" style="width:' +
          progressPercent(p).toFixed(1) + '%"></div></div>' +
          escapeHTML(Math.max(1, Math.round((stop.getTime() - nowMs) / 60000)) + ' min left') + '</div>' +
          (watching
            ? '<span class="guide-tune watching">Watching on the TV</span>'
            : '<button class="guide-tune">Watch on the TV</button>') +
          '</div>' : '') +
        '</div></div>';
    });
    list.innerHTML = html;
  }

  // The Guide's pinned header changes height with the text size and the hint's
  // wrapping; the day headings stick just beneath it.
  function trackGuideHead() {
    var head = $('guide-head');
    if (!head) return;
    var set = function () {
      if (head.offsetHeight) {
        document.documentElement.style.setProperty('--guide-head-h', head.offsetHeight + 'px');
      }
    };
    if (window.ResizeObserver) new ResizeObserver(set).observe(head);
    set();
  }

  // guideTarget is a program to show when the Guide next opens, as a start
  // time in milliseconds: set by a Later card, so its tap lands on the
  // program rather than on what is on now.
  var guideTarget = null;

  function scrollGuideToNow() {
    var list = $('guide-list');
    if (guideTarget !== null) {
      var target = guideTarget;
      guideTarget = null;
      var row = null;
      Array.prototype.some.call(list.querySelectorAll('.guide-row'), function (r) {
        if (Number(r.dataset.start) === target) { row = r; return true; }
        return false;
      });
      if (row) {
        row.scrollIntoView({ block: 'center' });
        row.classList.remove('target');
        void row.offsetWidth; // restart the glow if it is already there
        row.classList.add('target');
        return;
      }
      toast('That is further ahead than the guide shows yet');
    }
    var onNow = list.querySelector('.guide-row.now');
    if (onNow && onNow.scrollIntoView) onNow.scrollIntoView({ block: 'center' });
  }

  function emptyRow(text) {
    var d = document.createElement('div');
    d.className = 'empty';
    d.textContent = text;
    return d;
  }

  function dayLabel(d, nowMs) {
    var same = function (a, b) {
      return a.getFullYear() === b.getFullYear() && a.getMonth() === b.getMonth() &&
        a.getDate() === b.getDate();
    };
    if (same(d, new Date(nowMs))) return 'Today';
    if (same(d, new Date(nowMs + 86400000))) return 'Tomorrow';
    return d.toLocaleDateString(undefined, { weekday: 'long', month: 'short', day: 'numeric' });
  }

  // --- Settings -------------------------------------------------------------

  function fillSoundSelect(sel, selected) {
    sel.innerHTML = '';
    var blank = document.createElement('option');
    blank.value = '';
    blank.textContent = 'Use the default';
    sel.appendChild(blank);
    sounds.forEach(function (s) {
      var o = document.createElement('option');
      o.value = s.id;
      o.textContent = s.name + (s.fallback ? ' (built in)' : '');
      if (s.id === selected) o.selected = true;
      sel.appendChild(o);
    });
  }

  function loadSounds() {
    return api('GET', 'api/sounds').then(function (d) {
      sounds = (d && d.sounds) || [];
      // Keep whatever is already chosen. loadSettings owns which sound is the
      // default and fills this from /api/settings.
      fillSoundSelect($('set-sound'), $('set-sound').value);

      var list = $('sound-list');
      list.innerHTML = '';
      sounds.forEach(function (s) {
        var row = document.createElement('div');
        row.className = 'row';
        row.innerHTML = '<span>' + escapeHTML(s.name) +
          '<span class="row-sub">' + escapeHTML(s.id) + (s.fallback ? ' · built in' : '') + '</span></span>';
        var btn = document.createElement('button');
        btn.className = 'round-btn accent';
        btn.dataset.sound = s.id;
        btn.dataset.name = s.name;
        setPreviewButton(btn, s.id === previewing, s.name);
        btn.addEventListener('click', function () { togglePreview(s.id); });
        row.appendChild(btn);
        list.appendChild(row);
      });
      renderAlarms();
    }).catch(fail);
  }

  // savedSettings is the last state the daemon accepted. It is what a rejected
  // change reverts to, and what supplies the timezone for changes made while
  // that field is being typed into.
  var savedSettings = null;

  function loadSettings() {
    return api('GET', 'api/settings').then(function (s) {
      savedSettings = s;
      applySettings(s);
    }).catch(fail);
  }

  // applySettings puts a settings document back into the controls, so a
  // rejected change visibly snaps back rather than leaving the form showing
  // something the device never accepted.
  function applySettings(s) {
    // The timezone is left alone while it is being typed into.
    if (document.activeElement !== $('set-timezone')) $('set-timezone').value = s.timezone || '';
    $('set-clock24').checked = !!s.clock_24h;
    $('set-display-on').checked = !!s.display_on;
    tvAudio = s.tv_audio_output || 'hdmi';
    renderTVAudio();
    applyRemoteAccess(s);
    fillSoundSelect($('set-sound'), s.default_sound_id);
    renderAlarms();
  }

  // saveSettings sends the whole document, because the API compares against
  // the current state rather than patching fields. Building it from the
  // controls rather than from savedSettings means two changes in quick
  // succession both survive: each request carries the complete intent, so the
  // later one cannot undo the earlier.
  //
  // The timezone is the exception. It is typed rather than chosen, so while it
  // is being edited its value is half a word and would fail validation for the
  // whole document. Until the field itself reports a change, the last accepted
  // timezone is sent instead.
  function saveSettings(includeTypedTimezone) {
    var timezone = includeTypedTimezone
      ? $('set-timezone').value.trim()
      : (savedSettings ? savedSettings.timezone : $('set-timezone').value.trim());

    return api('PUT', 'api/settings', {
      timezone: timezone,
      clock_24h: $('set-clock24').checked,
      tv_audio_output: tvAudio,
      remote_access_enabled: $('set-remote').checked,
      display_on: $('set-display-on').checked,
      default_sound_id: $('set-sound').value,
      // The overlay has no control any more: it is always on. The field still
      // has to be sent, because the device compares the whole settings document
      // against what it holds and would read a missing value as false --
      // switching the overlay off permanently, with nothing left to switch it
      // back on.
      channel_overlay_enabled: true
    }).then(function (s) {
      if (s) {
        savedSettings = s;
        applySettings(s);
      }
      return refresh();
    }).catch(function (e) {
      fail(e);
      // Put the controls back to what the device actually has.
      if (savedSettings) applySettings(savedSettings);
    });
  }

  // applyRemoteAccess shows the switch only where it could work.
  //
  // Connect may not be installed, and a device that was never signed in cannot
  // be reached however many times the switch is flipped. Hiding it in those
  // cases is more honest than offering a control that silently does nothing.
  function applyRemoteAccess(s) {
    var available = !!s.remote_access_available;
    $('remote-row').hidden = !available;
    $('remote-hint').hidden = !available;
    $('set-remote').checked = !!s.remote_access_enabled;
  }

  // --- System -------------------------------------------------------------

  // kvRows fills a group with name/value rows. statusClass, where given, colors
  // the value the way the health rows do.
  function kvRows(el, pairs) {
    el.innerHTML = '';
    pairs.forEach(function (p) {
      var row = document.createElement('div');
      row.className = 'row';
      row.innerHTML = '<span>' + escapeHTML(p[0]) + '</span>' +
        '<span class="value' + (p[2] ? ' ' + p[2] : '') + '">' + escapeHTML(String(p[1])) + '</span>';
      el.appendChild(row);
    });
  }

  function renderAppVersion(serverVersion) {
    var stale = loadedVersion !== null && serverVersion !== loadedVersion;
    var rows = [['Running', serverVersion || '—', stale ? 'degraded' : '']];
    if (stale) rows.push(['This app', loadedVersion, 'degraded']);
    kvRows($('app-version'), rows);

    // A label rather than an automatic reload: the user might be part-way
    // through editing an alarm, and pulling the page out from under them to
    // save a tap would be rude.
    $('btn-refresh-app').textContent = stale ? 'Refresh app — update ready' : 'Refresh app';
    $('btn-refresh-app').className = 'btn wide' + (stale ? ' primary' : '');
  }

  // refreshApp reloads the companion app.
  //
  // Everything is served with Cache-Control: no-cache, so the browser
  // revalidates and an ordinary reload already picks up new code. The service
  // worker and Cache Storage are cleared first anyway: a stale worker would
  // otherwise quietly serve the old app forever.
  //
  // location.reload(true) is deliberately not used -- the argument has been
  // ignored by every current browser for years.
  function refreshApp() {
    var cleanup = Promise.resolve();

    if (navigator.serviceWorker && navigator.serviceWorker.getRegistrations) {
      cleanup = cleanup.then(function () {
        return navigator.serviceWorker.getRegistrations().then(function (regs) {
          return Promise.all(regs.map(function (r) { return r.unregister(); }));
        });
      }).catch(function () { /* nothing registered, or not permitted */ });
    }

    if (window.caches && caches.keys) {
      cleanup = cleanup.then(function () {
        return caches.keys().then(function (keys) {
          return Promise.all(keys.map(function (k) { return caches.delete(k); }));
        });
      }).catch(function () { /* no Cache Storage to clear */ });
    }

    // Reload either way: failing to clear a cache that may not even exist must
    // not leave the button doing nothing.
    cleanup.then(function () { location.reload(); }, function () { location.reload(); });
  }

  // diskFreeText renders free space in the largest sensible unit. Returns an
  // empty string when the daemon could not read it, so the row falls back to
  // the plain status rather than claiming "0 MB free".
  function diskFreeText(details) {
    if (!details || typeof details.disk_free_mb !== 'number') return '';
    var mb = details.disk_free_mb;
    if (mb <= 0) return '';
    if (mb >= 1024) return (mb / 1024).toFixed(1) + ' GB';
    return mb + ' MB';
  }

  function renderSystem() {
    api('GET', 'api/health').then(function (h) {
      var rows = [['Overall', h.status.toUpperCase(), cssStatus(h.status)]];
      Object.keys(h.components).sort().forEach(function (k) {
        // "disk OK" says less than the number does, and the number is the whole
        // reason the component exists, so it is shown alongside the state.
        var label = h.components[k].toUpperCase();
        if (k === 'disk') {
          var free = diskFreeText(h.details);
          if (free) label = free + ' free · ' + label;
        }
        rows.push([k, label, cssStatus(h.components[k])]);
      });
      rows.push(['Uptime', h.uptime]);
      kvRows($('health'), rows);

      if (loadedVersion === null) loadedVersion = h.version;
      renderAppVersion(h.version);
    }).catch(function () { /* the system section is best-effort */ });

    loadFirmware();
    renderWiFi();
  }

  function renderWiFi() {
    var wifi = (state && state.wifi) || {};
    kvRows($('wifi-status'), [
      ['Mode', wifi.mode || 'unknown'],
      ['Network', wifi.ssid || '—'],
      ['Address', wifi.ipv4 || '—'],
      ['Hostname', wifi.hostname || (state && state.hostname) || '—']
    ]);
  }

  // --- Controller firmware -------------------------------------------------

  // firmwareWasUpdating remembers the last status seen, so the end of an update
  // is announced once rather than on every later render.
  var firmwareWasUpdating = false;
  var firmwarePoll = null;

  function loadFirmware() {
    return api('GET', 'api/firmware').then(renderFirmware).catch(function () {});
  }

  function renderFirmware(fw) {
    if (!fw) return;
    kvRows($('firmware-status'), [
      // Firmware from before versions were reported cannot say what it is.
      ['Running', fw.running || 'unknown'],
      ['Available', fw.available || '—']
    ]);

    var btn = $('btn-update-firmware');
    btn.disabled = !fw.update_available || fw.updating;
    btn.textContent = fw.updating ? 'Updating…' : 'Update firmware';
    btn.className = 'btn wide' + (fw.update_available && !fw.updating ? ' primary' : '');

    var hint;
    if (fw.updating) {
      hint = 'Installing. The display and knobs stop for about fifteen seconds, then come back on their own.';
    } else if (fw.last_result === 'failed') {
      hint = 'The last update did not finish: ' + (fw.last_error || 'unknown error') + '.';
    } else if (fw.update_available) {
      hint = 'Newer firmware is available. The display and knobs stop for about fifteen seconds while it installs.';
    } else if (!fw.available) {
      hint = 'There is no firmware on the Timeblaster to install.';
    } else if (fw.running === fw.available) {
      hint = 'The clock firmware is up to date.';
    } else {
      hint = 'The controller is not responding, so it cannot be updated right now.';
    }
    $('firmware-hint').textContent = hint;

    if (firmwareWasUpdating && !fw.updating) {
      if (fw.last_result === 'updated') toast('Clock firmware updated.');
      else if (fw.last_result === 'failed') toast('Firmware update failed: ' + (fw.last_error || 'unknown error'), true);
    }
    firmwareWasUpdating = !!fw.updating;

    // The result normally arrives as an event. Polling as well covers a
    // WebSocket that dropped mid-update and would otherwise leave the button
    // saying Updating forever.
    if (fw.updating && !firmwarePoll) {
      firmwarePoll = setInterval(loadFirmware, 3000);
    } else if (!fw.updating && firmwarePoll) {
      clearInterval(firmwarePoll);
      firmwarePoll = null;
    }
  }

  function cssStatus(s) {
    if (s === 'ok') return 'ok';
    if (s === 'down' || s === 'unhealthy') return 'down';
    if (s === 'degraded') return 'degraded';
    return 'unknown';
  }

  function escapeHTML(s) {
    return String(s === undefined || s === null ? '' : s).replace(/[&<>"']/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
    });
  }

  // --- Wiring -------------------------------------------------------------

  var TABS = ['home', 'alarms', 'watch', 'guide', 'settings'];

  function selectTab(name) {
    currentTab = name;
    TABS.forEach(function (t) {
      $('tab-' + t).hidden = t !== name;
    });
    Array.prototype.forEach.call(document.querySelectorAll('.tab'), function (b) {
      b.classList.toggle('active', b.dataset.tab === name);
    });
    window.scrollTo(0, 0);
    if (name === 'settings') renderSystem();
    // The full guide is fetched on first open rather than at start-up: it is a
    // couple of days of scheduling and most sessions never look at it.
    if (name === 'guide') {
      if (!guideData || guideData.hours < GUIDE_FULL_HOURS || guideIsStale()) {
        loadGuide(false).then(scrollGuideToNow);
      } else {
        renderGuide();
        scrollGuideToNow();
      }
    }
    if ((name === 'home' || name === 'watch') && guideIsStale()) loadGuide(false, true);
    if (name === 'home' && highlightsStale()) loadHighlights();
  }

  function wire() {
    Array.prototype.forEach.call(document.querySelectorAll('.tab'), function (b) {
      b.addEventListener('click', function () { selectTab(b.dataset.tab); });
    });

    // Home's shortcuts.
    $('btn-quick-channels').addEventListener('click', function () { selectTab('watch'); });
    $('btn-quick-sound').addEventListener('click', function () {
      chooseTVAudio(tvAudio === 'speaker' ? 'hdmi' : 'speaker');
    });
    $('btn-quick-standby').addEventListener('click', function () {
      api('POST', 'api/channels/clear').then(function () { toast('Showing the standby image'); return refresh(); }).catch(fail);
    });
    $('now-card').addEventListener('click', function () { selectTab('guide'); });

    $('btn-refresh-app').addEventListener('click', function () {
      toast('Reloading…');
      refreshApp();
    });

    $('btn-refresh-guide').addEventListener('click', function () { loadGuide(true).then(scrollGuideToNow); });

    // Delegated, and bound once here rather than inside renderGuide: that
    // function re-runs on every channel chip, so binding there would stack a
    // fresh listener each time and fire one request per past render.
    //
    // The listing shows a single channel at a time, so any row in it
    // unambiguously means "tune this channel" -- you cannot tune to a
    // program that has not started, only to the channel carrying it.
    $('guide-list').addEventListener('click', function (e) {
      var row = e.target.closest ? e.target.closest('.guide-row') : null;
      if (!row || !guideChannel) return;
      var mode = screenInfo().mode || 'tv';
      if (mode !== 'tv' && mode !== 'guide') {
        toast('Turn the MODE knob to TV to change channels.');
        return;
      }
      var number = guideChannel;
      api('POST', 'api/channels/select', { number: number })
        .then(function () { toast('Channel ' + number); return refresh(); })
        .then(renderGuide)
        .catch(fail);
    });

    $('watch-seg').addEventListener('click', function (e) {
      var b = e.target.closest ? e.target.closest('.seg-btn') : null;
      if (!b) return;
      watchView = b.dataset.view;
      renderWatch();
    });
    ['watch-audio', 'set-tv-audio'].forEach(function (id) {
      $(id).addEventListener('click', function (e) {
        var b = e.target.closest ? e.target.closest('.seg-btn') : null;
        if (b) chooseTVAudio(b.dataset.audio);
      });
    });

    $('btn-add').addEventListener('click', function () { openEditor(null); });

    $('ed-time').addEventListener('input', function () {
      $('ed-time').classList.remove('invalid');
    });

    $('ed-save').addEventListener('click', saveAlarm);
    $('ed-cancel').addEventListener('click', closeEditor);
    $('ed-delete').addEventListener('click', deleteAlarm);
    $('editor').addEventListener('click', function (e) {
      if (e.target === $('editor')) closeEditor();
    });
    $('ed-preview').addEventListener('click', function () { togglePreview($('ed-sound').value); });
    $('ed-sound').addEventListener('change', renderPreviewButtons);
    $('ed-snooze-dec').addEventListener('click', function () { edSnooze = Math.max(0, edSnooze - 1); renderSteppers(); });
    $('ed-snooze-inc').addEventListener('click', function () { edSnooze = Math.min(SNOOZE_MAX, edSnooze + 1); renderSteppers(); });
    $('ed-autostop-dec').addEventListener('click', function () { stepAutoStop(-1); });
    $('ed-autostop-inc').addEventListener('click', function () { stepAutoStop(1); });

    $('btn-dismiss').addEventListener('click', function () {
      api('POST', 'api/alarm/dismiss').then(refresh).catch(fail);
    });
    $('btn-dismiss-snoozed').addEventListener('click', function () {
      api('POST', 'api/alarm/dismiss').then(refresh).catch(fail);
    });
    $('btn-snooze').addEventListener('click', function () {
      api('POST', 'api/alarm/snooze').then(refresh).catch(fail);
    });

    $('btn-refresh-channels').addEventListener('click', function () {
      api('POST', 'api/channels/refresh')
        .then(function () {
          toast('Refreshing channels…');
          setTimeout(function () { refresh(); loadGuide(false, true); }, 1500);
        })
        .catch(fail);
    });
    $('btn-clear-channel').addEventListener('click', function () {
      api('POST', 'api/channels/clear').then(function () { toast('Showing the standby image'); return refresh(); }).catch(fail);
    });

    // Every control saves itself: act on change, say nothing on success, and
    // snap back with an explanation if the device refuses. The TV sound
    // control is a pair of buttons and saves through chooseTVAudio instead.
    ['set-clock24', 'set-display-on', 'set-sound', 'set-remote'].forEach(function (id) {
      $(id).addEventListener('change', function () { saveSettings(false); });
    });
    // The timezone fires on commit -- blur or Enter -- not on every keystroke.
    $('set-timezone').addEventListener('change', function () { saveSettings(true); });
    $('btn-stop-preview').addEventListener('click', function () {
      setPreviewing(null);
      api('POST', 'api/sounds/preview/stop').catch(fail);
    });

    $('btn-restart').addEventListener('click', function () { powerOff(true); });
    $('btn-shutdown').addEventListener('click', function () { powerOff(false); });

    $('btn-update-firmware').addEventListener('click', function () {
      if (!confirm('Update the clock firmware? The display and knobs will stop for about fifteen seconds while it installs. Do not unplug the Timeblaster until it finishes.')) return;
      var btn = $('btn-update-firmware');
      btn.disabled = true;
      api('POST', 'api/firmware/update')
        .then(renderFirmware)
        .catch(function (err) { fail(err); loadFirmware(); });
    });

    $('btn-wifi-setup').addEventListener('click', function () {
      if (!confirm('Start Wi-Fi setup mode? The Timeblaster will leave your network and this app will stop responding.')) return;
      api('POST', 'api/wifi/setup')
        .then(function () { toast('Setup mode starting. Join the TIMEBLASTER-SETUP network.'); })
        .catch(fail);
    });

    $('btn-offline-retry').addEventListener('click', retryNow);

    // The browser's own view of connectivity. onLine going false is immediate
    // and certain; going true only means an interface came up, so it is a
    // prompt to retry rather than proof the Timeblaster is there.
    window.addEventListener('offline', function () { scheduleOffline(); });
    window.addEventListener('online', retryNow);

    // Refetch when the app returns to the foreground: a phone suspends the
    // socket, and the user expects the clock to be right the instant they look.
    document.addEventListener('visibilitychange', function () {
      if (!document.hidden) {
        refresh(); loadAlarms();
        if (guideIsStale()) loadGuide(false, currentTab !== 'guide');
        // Coming back from the background is the moment a stale socket is most
        // likely, and the most likely moment for the user to be somewhere else.
        if (!ws || ws.readyState !== 1) retryNow();
      }
    });
  }

  // iOS fires these non-standard gesture events for pinch, and older versions
  // honor them even where touch-action would otherwise have stopped it. They
  // are the last of the three layers described in app.css.
  function refuseZoomGestures() {
    ['gesturestart', 'gesturechange', 'gestureend'].forEach(function (name) {
      document.addEventListener(name, function (e) { e.preventDefault(); }, { passive: false });
    });
    // Double-tap zoom needs nothing here: a touch-action value that does not
    // include zoom disables double-tap as well as pinch. Swallowing touchend
    // to block it would also swallow the click that follows, so tapping two
    // guide rows in quick succession would lose the second one.
  }

  // --- Install gate -------------------------------------------------------

  // installPrompt holds Chromium's beforeinstallprompt event so the gate can
  // offer a real one-tap install. Registered at the top level rather than inside
  // start(), because the event can fire before DOM ready and is not replayed.
  var installPrompt = null;
  window.addEventListener('beforeinstallprompt', function (e) {
    e.preventDefault();
    installPrompt = e;
    var btn = document.getElementById('btn-install');
    if (btn && document.body.classList.contains('gated')) btn.hidden = false;
  });

  // The escape hatch. Detection cannot be perfect across every browser, and
  // getting it wrong would leave the only interface to the device unreachable,
  // so "?browser=1" always gets in. Remembered for the session so a reload does
  // not throw the user straight back out.
  var BROWSER_OVERRIDE = 'browser=1';
  var OVERRIDE_KEY = 'tb.allowBrowser';

  function rememberOverride() {
    try { sessionStorage.setItem(OVERRIDE_KEY, '1'); } catch (e) { /* not essential */ }
  }

  function overrideActive() {
    if (location.search.indexOf(BROWSER_OVERRIDE) !== -1) {
      rememberOverride();
      return true;
    }
    try {
      return sessionStorage.getItem(OVERRIDE_KEY) === '1';
    } catch (e) {
      return false; // private mode, or storage blocked
    }
  }

  // isInstalled reports whether this page was launched as an installed app.
  //
  // Two mechanisms, because neither covers everything: display-mode is the
  // standard and is what Android and desktop report, while navigator.standalone
  // is the only signal older iOS gives.
  function isInstalled() {
    if (navigator.standalone === true) return true;
    if (!window.matchMedia) return false;
    var modes = ['standalone', 'fullscreen', 'minimal-ui'];
    for (var i = 0; i < modes.length; i++) {
      try {
        if (window.matchMedia('(display-mode: ' + modes[i] + ')').matches) return true;
      } catch (e) { /* older browsers reject the query */ }
    }
    return false;
  }

  // describePlatform works out which set of instructions to show.
  //
  // User-agent sniffing is the wrong tool for almost everything, but "which menu
  // does this browser hide Add to Home Screen behind" is precisely a question
  // about the browser, and nothing feature-detectable answers it.
  function describePlatform() {
    var ua = navigator.userAgent || '';
    // iPadOS reports itself as a Mac, so touch points are the tell.
    var iOS = /iPad|iPhone|iPod/.test(ua) ||
      (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
    // Every iOS browser is WebKit underneath, but only Safari can install.
    var iOSOther = iOS && /CriOS|FxiOS|EdgiOS|OPiOS/.test(ua);
    var firefox = !iOS && /Firefox/.test(ua);
    var chromium = !iOS && /Chrome|Chromium|CrMo|Edg|SamsungBrowser|OPR/.test(ua);
    return {
      iOSSafari: iOS && !iOSOther,
      iOSOther: iOSOther,
      android: /Android/.test(ua),
      firefox: firefox,
      chromium: chromium,
      // Chromium refuses to install from an insecure origin. The Timeblaster is
      // served over plain HTTP, so on those browsers installing is unavailable
      // however far the user digs through the menus.
      secure: window.isSecureContext !== false,
    };
  }

  // installAdvice returns what to tell the user, and whether installing is
  // possible here at all.
  function installAdvice() {
    var p = describePlatform();

    if (p.iOSSafari) {
      // Safari's Add to Home Screen is a browser feature and works over plain
      // HTTP, so iOS needs no caveat.
      return {
        possible: true,
        steps: [
          'Tap the <strong>Share</strong> button at the bottom of Safari.',
          'Scroll down and tap <strong>Add to Home Screen</strong>.',
          'Tap <strong>Add</strong>, then open Timeblaster from your home screen.',
        ],
      };
    }
    if (p.iOSOther) {
      return {
        possible: false,
        note: 'Only Safari can add an app to the iOS home screen.',
        steps: [
          'Open <strong>Safari</strong> and go to this same address.',
          'Tap <strong>Share</strong>, then <strong>Add to Home Screen</strong>.',
        ],
      };
    }
    if (p.chromium && p.secure) {
      return {
        possible: true,
        steps: p.android ? [
          'Open the browser menu (top right).',
          'Tap <strong>Install app</strong>, or <strong>Add to Home screen</strong>.',
          'Confirm, then open Timeblaster from your home screen.',
        ] : [
          'Click the <strong>install icon</strong> in the address bar, or open the browser menu.',
          'Choose <strong>Install Timeblaster</strong>.',
          'Launch it from your applications or desktop.',
        ],
      };
    }
    if (p.chromium && !p.secure) {
      // The honest answer: Chromium will not install from http://, so there are
      // no steps that would work here.
      return {
        possible: false,
        note: 'This browser only installs apps from secure (HTTPS) addresses, and the Timeblaster is served over plain HTTP, so it cannot be installed here. On an iPhone or iPad, Safari can add it to the home screen over HTTP.',
        steps: [],
      };
    }
    if (p.firefox) {
      return {
        possible: false,
        note: 'Firefox cannot install web apps on this platform. Use Safari on iOS, or a Chromium browser over HTTPS.',
        steps: [],
      };
    }
    return {
      possible: false,
      note: 'This browser may not support installing web apps. Look for "Add to Home Screen" or "Install" in its menu.',
      steps: [],
    };
  }

  // showInstallGate renders the gate and deliberately does not start the app:
  // no socket, no polling, no API calls.
  function showInstallGate() {
    var advice = installAdvice();
    document.body.classList.add('gated');
    $('install-gate').hidden = false;

    var list = $('install-steps');
    list.innerHTML = '';
    advice.steps.forEach(function (html) {
      var li = document.createElement('li');
      li.innerHTML = html; // fixed strings from installAdvice, never user input
      list.appendChild(li);
    });
    list.hidden = advice.steps.length === 0;

    if (advice.note) {
      $('install-note').textContent = advice.note;
      $('install-note').hidden = false;
    }

    // Chromium may have fired its prompt before this ran.
    if (installPrompt) $('btn-install').hidden = false;
    $('btn-install').addEventListener('click', function () {
      if (!installPrompt) return;
      installPrompt.prompt();
      installPrompt = null;
      $('btn-install').hidden = true;
    });

    // Only offered where the instructions cannot be followed. Without it a
    // browser that physically cannot install would have no way in at all.
    if (!advice.possible) {
      var cont = $('btn-install-continue');
      cont.hidden = false;
      cont.addEventListener('click', function () {
        rememberOverride();
        location.reload();
      });
    }

    // Reveal the app as soon as it is installed, without the user having to
    // find a reload button.
    window.addEventListener('appinstalled', function () { location.reload(); });
    if (window.matchMedia) {
      try {
        var mq = window.matchMedia('(display-mode: standalone)');
        var onChange = function (e) { if (e.matches) location.reload(); };
        if (mq.addEventListener) mq.addEventListener('change', onChange);
        else if (mq.addListener) mq.addListener(onChange);
      } catch (e) { /* older browsers: the user can reload */ }
    }

    refuseZoomGestures();
  }

  function wake() {
    api('POST', 'api/wake').catch(function () { /* the screen will just stay as it is */ });
  }

  function startApp() {
    wire();
    refuseZoomGestures();
    trackGuideHead();
    selectTab('home');
    refresh().then(loadSounds).then(loadSettings).then(loadAlarms);
    loadHighlights();
    $('now-strip').addEventListener('scroll', markStripDot, { passive: true });

    // Opening the app, or coming back to it, counts as using the Timeblaster:
    // it wakes the TV's night screen as a knob or button would.
    wake();
    document.addEventListener('visibilitychange', function () {
      if (!document.hidden) wake();
    });
    connect();
    clockTimer = setInterval(renderClock, 1000);
    // "On now" ages; keep it fresh while the app is open.
    setInterval(function () {
      if (!document.hidden && guideIsStale()) loadGuide(false, currentTab !== 'guide');
      if (!document.hidden && currentTab === 'home') loadHighlights();
    }, 60000);

    if ('serviceWorker' in navigator) {
      navigator.serviceWorker.register('sw.js').catch(function () { /* offline support is optional */ });
    }
  }

  function start() {
    if (isInstalled() || overrideActive()) {
      startApp();
      return;
    }
    showInstallGate();
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', start);
  } else {
    start();
  }
})();
