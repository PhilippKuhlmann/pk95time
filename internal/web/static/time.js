// PK95 Time: what only Time does, in plain JS on top of pk95-ui.js (PK95 Design), which brings
// dialogs, confirm, toast, tables, charts, dropdowns and the connection notice. The pages render
// on the server from the API; actions call /api/* with the session cookie and the CSRF token,
// then reload the page part [data-page] (swap) and show a message.
(() => {
    'use strict';

    const $ = (sel, root = document) => root.querySelector(sel);
    const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];
    const ui = () => window.pk95ui;
    const toast = (kind, text) => ui().toast(kind, text);

    // ------------------------------------------------------------------ formatting (format.go)

    const number = (v, dec) => Math.abs(v).toLocaleString('de-DE', { minimumFractionDigits: dec, maximumFractionDigits: dec });
    const ms = (v) => {
        const a = Math.abs(Number(v) || 0);
        if (a < 1) return number(a, 3) + ' ms';
        if (a < 10) return number(a, 2) + ' ms';
        if (a < 1000) return number(a, 1) + ' ms';
        if (a < 60000) return number(a / 1000, 2) + ' s';
        const s = Math.round(a / 1000);
        return Math.floor(s / 60) + ' min ' + (s % 60) + ' s';
    };
    const signedMs = (v) => (v === null || v === undefined ? '—' : (v < 0 ? '−' : '+') + ms(v));
    const int = (v) => (/^-?\d+$/.test(String(v).trim()) ? parseInt(String(v).trim(), 10) : String(v).trim());

    // ------------------------------------------------------------------ the API

    class ApiError extends Error {
        constructor(status, message, data) {
            super(message);
            this.status = status;
            this.data = data;
        }
    }

    const csrf = () => $('meta[name="csrf-token"]')?.content || $('input[name="csrf_token"]')?.value || '';

    // api: JSON in and out. Without a connection the design's notice appears; an expired
    // session (401) goes to the login, or with unsaved input shows a notice (loggedOut). Signed in
    // again in another tab, a refused write fetches the new CSRF token and is sent once more.
    async function api(path, { method = 'GET', body, again = false } = {}) {
        const headers = { Accept: 'application/json', 'X-CSRF-Token': csrf() };
        if (body !== undefined) headers['Content-Type'] = 'application/json';
        let res;
        try {
            res = await fetch(path, { method, credentials: 'same-origin', headers, body: body === undefined ? undefined : JSON.stringify(body) });
        } catch {
            ui().checkConnection();
            throw new ApiError(0, 'PK95 Time ist gerade nicht erreichbar. Deine Eingaben bleiben stehen.');
        }
        const text = await res.text();
        let data = null;
        try { data = text ? JSON.parse(text) : null; } catch { data = text; }
        if (res.status === 401 && !path.startsWith('/login')) loggedOut();
        if (res.status === 403 && method !== 'GET' && !again && !path.startsWith('/login') && await freshToken()) {
            return api(path, { method, body, again: true });
        }
        if (res.ok) $('[data-logged-out]')?.remove();
        if (!res.ok) throw new ApiError(res.status, (data && typeof data === 'object' && (data.error || data.message)) || 'Fehler ' + res.status + '.', data);
        return data;
    }

    // ------------------------------------------------------------------ unsaved changes

    // the forms of a page that note their unsaved changes (the source dialog has pk95-ui's own)
    const formKinds = ['data-network-form', 'data-server-form', 'data-settings-form', 'data-dns-form', 'data-passkey-add', 'data-passkey-confirm'];
    function formKey(form) {
        const kind = formKinds.find((k) => form.hasAttribute(k));
        if (!kind) return null;
        const v = form.getAttribute(kind);
        return '[' + kind + (v ? '="' + v + '"' : '') + ']';
    }
    for (const name of ['input', 'change']) {
        document.addEventListener(name, (e) => {
            const form = e.target.closest?.('[data-page] form');
            if (form && formKey(form)) form.dataset.dirty = '1';
        });
    }
    document.addEventListener('reset', (e) => { if (e.target.dataset) delete e.target.dataset.dirty; });
    const saved = (form) => { delete form.dataset.dirty; };
    const wizardOpen = (root = document) => !!$('[data-wizard]:not([hidden])', root);
    const unsaved = () => !!document.querySelector('[data-page] form[data-dirty], dialog[open][data-dirty]');

    // loggedOut: the session is gone (a restart, idle too long). With unsaved input the page stays
    // and says so, the login opens beside it; otherwise straight to the login.
    function loggedOut() {
        if (!unsaved()) {
            location.href = '/login';
            return;
        }
        if ($('[data-logged-out]')) return;
        const note = document.createElement('div');
        note.className = 'pk-note pk-note--red';
        note.setAttribute('role', 'alert');
        note.dataset.loggedOut = '';
        note.innerHTML = '<div><b>Du bist abgemeldet</b>Kopiere deine Eingaben und melde dich neu an.</div>' +
            '<a class="pk-btn pk-btn--plain pk-btn--small" href="/login" target="_blank" rel="noopener">Neu anmelden</a>';
        ($('dialog[open] .pk-dialog__body') || $('[data-page]'))?.prepend(note);
    }

    // freshToken: the CSRF token of the current session (after signing in again in another tab);
    // true when it changed.
    async function freshToken() {
        try {
            const res = await fetch(location.pathname, { credentials: 'same-origin', headers: { Accept: 'text/html' } });
            if (!res.ok || res.redirected) return false;
            const token = new DOMParser().parseFromString(await res.text(), 'text/html').querySelector('meta[name="csrf-token"]')?.content;
            const meta = $('meta[name="csrf-token"]');
            if (!token || !meta || token === meta.content) return false;
            meta.content = token;
            $$('input[name="csrf_token"]').forEach((i) => { i.value = token; });
            return true;
        } catch {
            return false;
        }
    }

    // busy: the button turns busy while fn runs (site/bausteine/knoepfe.html → Beschäftigt).
    async function busy(button, fn) {
        if (button?.disabled) return undefined;
        button?.setAttribute('aria-busy', 'true');
        if (button) button.disabled = true;
        try {
            return await fn();
        } finally {
            button?.removeAttribute('aria-busy');
            if (button) button.disabled = false;
        }
    }

    // ------------------------------------------------------------------ field errors

    const sprite = () => ($('svg.pk-icon use')?.getAttribute('href') || '/ui/icons.svg').split('#')[0];
    let errorIDs = 0;

    function clearErrors(form) {
        $$('[data-error]', form).forEach((slot) => { slot.hidden = true; slot.textContent = ''; });
        $$('[aria-invalid="true"]', form).forEach((c) => c.removeAttribute('aria-invalid'));
    }

    // fieldError: the message under the field (site/bausteine/formulare.html); false without a slot
    function fieldError(form, key, msg) {
        const slot = form.querySelector('[data-error="' + CSS.escape(key) + '"]');
        if (!slot) return false;
        slot.id ||= 'tm-error-' + ++errorIDs;
        slot.innerHTML = '<svg class="pk-icon" aria-hidden="true"><use href="' + sprite() + '#warn"/></svg>';
        slot.append(' ' + msg);
        slot.hidden = false;
        const control = form.querySelector('[name="' + CSS.escape(key) + '"]:not([disabled])');
        if (control) {
            control.setAttribute('aria-invalid', 'true');
            control.setAttribute('aria-describedby', slot.id);
        }
        return true;
    }

    // fail: field errors of a 422 at their fields, everything else as a message
    function fail(e, form, map = (k) => k) {
        const fields = e?.status === 422 && e.data && typeof e.data === 'object' ? e.data.fields : null;
        if (form && fields && Object.keys(fields).length > 0) {
            let shown = false;
            for (const [k, v] of Object.entries(fields)) shown = fieldError(form, map(k), v) || shown;
            if (shown) return;
        }
        toast('error', e?.message || 'PK95 Time antwortet nicht.');
    }

    document.addEventListener('input', (e) => {
        const control = e.target;
        if (!(control instanceof Element) || control.getAttribute('aria-invalid') !== 'true') return;
        const slot = control.form?.querySelector('[data-error="' + CSS.escape(control.name) + '"]');
        if (slot) { slot.hidden = true; control.removeAttribute('aria-invalid'); }
    });

    // ------------------------------------------------------------------ swap and live refresh

    let loading = null;
    let refreshTimer = null;

    // swap: loads url and replaces [data-page]; the focused field keeps its focus and caret,
    // sorted tables keep their order.
    async function swap(url) {
        const target = url || location.pathname + location.search;
        loading?.abort();
        const ctl = new AbortController();
        loading = ctl;
        let res;
        try {
            res = await fetch(target, { credentials: 'same-origin', headers: { Accept: 'text/html' }, signal: ctl.signal });
        } catch (e) {
            if (e.name !== 'AbortError') ui().checkConnection();
            return;
        } finally {
            if (loading === ctl) loading = null;
        }
        if (res.redirected && new URL(res.url).pathname === '/login') {
            loggedOut();
            return;
        }
        if (res.status >= 500) ui().checkConnection();
        if (!res.ok) return;
        const doc = new DOMParser().parseFromString(await res.text(), 'text/html');
        const next = doc.querySelector('[data-page]');
        const now = document.querySelector('[data-page]');
        if (!next || !now) return;
        const sorted = $$('table[id] th[aria-sort]', now).map((th) => [th.closest('table').id, th.cellIndex, th.getAttribute('aria-sort')]);
        const active = document.activeElement;
        const id = active && now.contains(active) ? active.id : '';
        const sel = id && 'selectionStart' in active ? [active.selectionStart, active.selectionEnd] : null;
        // unsaved forms move into the new page as they are (values, errors, listeners)
        const keep = $$('form[data-dirty]', now).map((f) => [formKey(f), f]).filter(([k]) => k);
        const wizard = wizardOpen(now);
        document.title = doc.title;
        now.replaceWith(document.adoptNode(next));
        for (const [key, form] of keep) $(key, next)?.replaceWith(form);
        if (wizard && keep.some(([k]) => k === '[data-network-form]')) {
            const w = $('[data-wizard]', next);
            if (w) w.hidden = false;
            const view = $('[data-network-view]', next);
            if (view) view.hidden = true;
        }
        for (const [table, index, dir] of sorted) {
            const th = document.getElementById(table)?.tHead?.rows[0]?.cells[index];
            const button = th?.querySelector('button');
            if (!button || th.getAttribute('aria-sort') === dir) continue;
            button.click();
            if (th.getAttribute('aria-sort') !== dir) button.click();
        }
        if (id) {
            const el = document.getElementById(id);
            if (el) {
                el.focus();
                if (sel) try { el.setSelectionRange(...sel); } catch { /* not a text field */ }
            }
        }
        startPage();
        scheduleRefresh();
    }

    // pageBusy: a dialog, the open wizard, unsaved input, a hidden tab or a focused field: the page
    // is not replaced by itself now.
    function pageBusy() {
        if (document.hidden || document.querySelector('dialog[open]') || wizardOpen() || unsaved()) return true;
        const a = document.activeElement;
        return !!(a && a.closest('[data-page]') && a.matches('input, select, textarea, .pk-combo *'));
    }

    // scheduleRefresh: every data-refresh seconds of the page (0 or none: never)
    function scheduleRefresh() {
        clearTimeout(refreshTimer);
        const seconds = Number(document.querySelector('[data-page]')?.dataset.refresh || 0);
        if (seconds <= 0) return;
        refreshTimer = setTimeout(() => (pageBusy() ? scheduleRefresh() : swap()), seconds * 1000);
    }

    document.addEventListener('pk-online', () => { if (!pageBusy()) swap(); });
    window.addEventListener('popstate', () => swap());

    // the period switchers: one query parameter, then swap (site/bausteine/navigation.html → Umschalter)
    document.addEventListener('pk-change', (e) => {
        const group = e.target.closest?.('[data-range]');
        if (!group) return;
        const u = new URL(location.href);
        u.searchParams.set(group.dataset.range, e.detail.value);
        history.pushState(null, '', u);
        swap(u.pathname + u.search);
    });

    // the host clock, ticking from the time of the last answer
    setInterval(() => {
        for (const el of $$('[data-clock-at]')) {
            if (!el.dataset.skew) el.dataset.skew = String(Number(el.dataset.clockAt) - Date.now());
            el.textContent = new Date(Date.now() + Number(el.dataset.skew)).toLocaleTimeString('de-DE');
        }
    }, 1000);

    // ------------------------------------------------------------------ Clients

    let searchTimer = null;
    function search(q) {
        const u = new URL(location.href);
        q = q.trim();
        if (q) u.searchParams.set('suche', q); else u.searchParams.delete('suche');
        history.replaceState(null, '', u);
        swap(u.pathname + u.search);
    }
    document.addEventListener('input', (e) => {
        if (!e.target.matches?.('[data-client-search]')) return;
        clearTimeout(searchTimer);
        searchTimer = setTimeout(() => search(e.target.value), 300);
    });

    async function clearCounters() {
        const yes = await ui().confirm({ title: 'Zähler aller Clients zurücksetzen?', button: 'Zurücksetzen',
            text: 'Die gespeicherten Anfragen und Abweisungen aller Clients werden gelöscht. Die Statistik der Anfragen bleibt.' });
        if (!yes) return;
        try {
            await api('/api/clients', { method: 'DELETE' });
            toast('success', 'Zähler der Clients zurückgesetzt.');
            swap();
        } catch (e) { fail(e); }
    }

    // ------------------------------------------------------------------ the network wizard (NetworkWizard.php)

    // control: the field of a family that counts in the current mode
    const control = (form, name) => form.querySelector('[name="' + name + '"]:not([disabled])');

    function networkForm(form) {
        if (form.dataset.ready) return;
        form.dataset.ready = '1';
        const net = JSON.parse(form.dataset.network || '{}');
        const d = net.defaults || {};
        const hostIps = (family) => (d.host_ips || []).filter((ip) => (family === 6) === ip.includes(':'));
        const mode = () => (form.elements.ip_mode.value === 'existing' ? 'existing' : 'managed');
        const suggested = (m) => (m !== 'existing' ? d.ipv4 || '' : 'existing_ipv4' in d ? d.existing_ipv4 || '' : hostIps(4)[0] || '');

        // the selects of mode "existing": the addresses of the LXC
        const options = (select, family, current) => {
            const list = [];
            if (family === 6) list.push(['', 'Ohne IPv6']);
            for (const ip of hostIps(family)) list.push([ip, ip]);
            if (family === 4 && hostIps(4).length === 0) list.push(['', 'Keine Adresse im LXC']);
            if (current && !hostIps(family).includes(current)) list.push([current, current + ' (nicht im LXC)']);
            select.replaceChildren(...list.map(([v, t]) => new Option(t, v)));
            select.value = current;
        };
        const fill = (m, first) => {
            for (const [family, fam] of [['ipv4', 4], ['ipv6', 6]]) {
                const keep = first && (net.ip_mode === 'existing') === (m === 'existing');
                const v = keep ? net[family] || '' : '';
                const value = family === 'ipv4' ? v || suggested(m) : v;
                form.querySelector('input[name="' + family + '"]').value = m === 'existing' ? '' : value;
                options(form.querySelector('select[name="' + family + '"]'), fam, m === 'existing' ? value : '');
            }
        };
        const apply = () => {
            const m = mode();
            for (const el of $$('[data-mode-field]', form)) {
                const on = el.dataset.modeField === m;
                el.hidden = !on;
                el.disabled = !on;
            }
            for (const el of $$('[data-mode-help]', form)) el.hidden = el.dataset.modeHelp !== m;
            for (const el of $$('[data-ip-result]', form)) el.hidden = true;
        };
        form.elements.dns_name.value = net.dns_name || '';
        fill(mode(), true);
        apply();
        form.elements.ip_mode.addEventListener('change', () => {
            clearErrors(form);
            fill(mode(), false);
            apply();
        });
    }

    async function probe(form, family) {
        const ip = control(form, family).value.trim();
        const q = new URLSearchParams({ ip, mode: form.elements.ip_mode.value });
        const r = await api('/api/network/check?' + q);
        const c = { ip: r.ip || ip, ok: !!r.ok, port: !!r.port_in_use, message: r.message || '' };
        const out = form.querySelector('[data-ip-result="' + family + '"]');
        const state = out.firstElementChild;
        state.className = 'pk-state pk-state--' + (!c.ok ? 'red' : c.port ? 'yellow' : 'green');
        state.textContent = (c.message || (c.ok ? 'Die Adresse ' + c.ip + ' ist frei.' : 'Die Adresse ' + c.ip + ' ist nicht frei.')) +
            (c.ok && c.port ? ' Speichern geht trotzdem; der Zeitserver antwortet erst, wenn der Port frei ist.' : '');
        out.dataset.result = !c.ok ? 'taken' : c.port ? 'port' : 'ok';
        out.hidden = false;
        return c;
    }

    async function checkAddress(button) {
        const form = button.form;
        const family = button.dataset.ipCheck;
        clearErrors(form);
        if (control(form, family).value.trim() === '') {
            fieldError(form, family, 'Bitte eine Adresse angeben.');
            return;
        }
        await busy(button, async () => {
            try { await probe(form, family); } catch (e) { fail(e, form, (k) => (k === 'ip' ? family : k)); }
        });
    }

    async function saveNetwork(form, button) {
        clearErrors(form);
        const mode = form.elements.ip_mode.value === 'existing' ? 'existing' : 'managed';
        const ipv4 = control(form, 'ipv4').value.trim();
        const ipv6 = control(form, 'ipv6').value.trim();
        const dns = form.elements.dns_name.value.trim().toLowerCase().replace(/\.$/, '');
        let bad = false;
        if (!/^(\d{1,3}\.){3}\d{1,3}$/.test(ipv4) || ipv4.split('.').some((n) => Number(n) > 255)) bad = fieldError(form, 'ipv4', 'Bitte eine IPv4-Adresse angeben, z. B. 192.0.2.123.');
        if (ipv6 !== '' && !/^[0-9a-fA-F:.]+$/.test(ipv6)) bad = fieldError(form, 'ipv6', 'Bitte eine IPv6-Adresse angeben oder das Feld leer lassen.') || bad;
        if (bad) return;
        await busy(button, async () => {
            try {
                const current = await api('/api/network');
                // check the addresses that change before the app touches the network
                for (const [family, ip] of [['ipv4', ipv4], ['ipv6', ipv6]]) {
                    if (ip === '' || (current[family] === ip && current.ip_mode === mode)) continue;
                    const c = await probe(form, family);
                    if (!c.ok) bad = fieldError(form, family, c.message || 'Die Adresse ist nicht frei.') || bad;
                }
                if (bad) return;
                await api('/api/network', { method: 'PUT', body: { ip_mode: mode, ipv4, ipv6, dns_name: dns } });
                saved(form);
                const changed = current.ipv4 !== ipv4 || current.ipv6 !== ipv6 || current.ip_mode !== mode;
                toast('success', changed
                    ? 'Adresse gespeichert. chronyd startet neu, nach wenigen Sekunden antwortet der Zeitserver auf ' + ipv4 + '.'
                    : 'DNS-Name gespeichert.');
                swap();
            } catch (e) { fail(e, form); }
        });
    }

    // ------------------------------------------------------------------ Einstellungen (Settings.php)

    const lines = (text) => String(text || '').split(/[\s,]+/).map((x) => x.trim()).filter((x) => x !== '');
    const serverNotices = { access: 'Zugriff gespeichert.', ratelimit: 'Ratenlimit gespeichert.', local: 'Rückfallebene gespeichert.' };
    const settingKeys = ['min_sources', 'offset_warn_ms', 'unsync_grace_minutes', 'source_unreachable_minutes', 'stats_days'];

    function serverBody(form, section) {
        const f = form.elements;
        if (section === 'access') return { enabled: f.enabled.checked, allow: lines(f.allow.value), deny: lines(f.deny.value) };
        if (section === 'ratelimit') {
            return { ratelimit: { enabled: f['ratelimit.enabled'].checked, interval: int(f['ratelimit.interval'].value),
                burst: int(f['ratelimit.burst'].value), leak: int(f['ratelimit.leak'].value) } };
        }
        return { local: { enabled: f['local.enabled'].checked, stratum: int(f['local.stratum'].value), orphan: f['local.orphan'].checked } };
    }

    // showServer: the saved values back into the form (the server may have normalised them)
    function showServer(form, section, v) {
        const f = form.elements;
        if (section === 'access') {
            f.enabled.checked = !!v.enabled;
            f.allow.value = (v.allow || []).join('\n');
            f.deny.value = (v.deny || []).join('\n');
        } else if (section === 'ratelimit') {
            const r = v.ratelimit || {};
            f['ratelimit.enabled'].checked = !!r.enabled;
            for (const k of ['interval', 'burst', 'leak']) if (r[k] !== undefined) f['ratelimit.' + k].value = r[k];
        } else {
            const l = v.local || {};
            f['local.enabled'].checked = !!l.enabled;
            if (l.stratum !== undefined) f['local.stratum'].value = l.stratum;
            f['local.orphan'].checked = !!l.orphan;
        }
    }

    async function saveServer(form, button) {
        const section = form.dataset.serverForm;
        clearErrors(form);
        await busy(button, async () => {
            try {
                const answer = await api('/api/server', { method: 'PUT', body: serverBody(form, section) });
                showServer(form, section, answer);
                saved(form);
                toast('success', serverNotices[section] + (answer.restarted ? ' chronyd wurde neu gestartet.' : ''));
            } catch (e) { fail(e, form, (k) => k.replace(/^(allow|deny)\.\d+$/, '$1')); }
        });
    }

    async function saveSettings(form, button) {
        clearErrors(form);
        const body = { resolve_client_names: form.elements.resolve_client_names.checked };
        for (const k of settingKeys) body[k] = int(form.elements[k].value);
        await busy(button, async () => {
            try {
                const v = await api('/api/settings', { method: 'PUT', body });
                for (const k of settingKeys) if (v[k] !== undefined) form.elements[k].value = v[k];
                form.elements.resolve_client_names.checked = !!v.resolve_client_names;
                saved(form);
                toast('success', 'Einstellungen gespeichert.');
            } catch (e) { fail(e, form); }
        });
    }

    async function saveDnsName(form, button) {
        clearErrors(form);
        const name = form.elements.dns_name.value.trim().toLowerCase().replace(/\.$/, '');
        await busy(button, async () => {
            try {
                const n = await api('/api/network');
                await api('/api/network', { method: 'PUT', body: { ip_mode: n.ip_mode || 'managed', ipv4: n.ipv4 || '', ipv6: n.ipv6 || '', dns_name: name } });
                saved(form);
                toast('success', name === '' ? 'DNS-Name entfernt.' : 'DNS-Name gespeichert.');
                swap();
            } catch (e) { fail(e, form); }
        });
    }

    async function removeNetwork(button) {
        const yes = await ui().confirm({ title: 'Adresse ' + button.dataset.address + ' entfernen?', text: button.dataset.text, button: 'Entfernen' });
        if (!yes) return;
        try {
            await api('/api/network', { method: 'DELETE' });
            toast('success', 'Adresse entfernt. PK95 Time gleicht nur noch die Uhr ab und beantwortet keine Anfragen.');
            swap();
        } catch (e) { fail(e); }
    }

    function showWizard(open) {
        const wizard = $('[data-wizard]');
        if (!wizard) return;
        wizard.hidden = !open;
        $('[data-network-view]').hidden = open;
        if (open) {
            $('select, input:not([disabled])', wizard)?.focus();
            return;
        }
        // "Abbrechen": the wizard's input goes, the other cards keep theirs (swap keeps unsaved forms)
        const form = $('[data-network-form]', wizard);
        if (form) saved(form);
        wizard.hidden = true;
        $('[data-network-view]').hidden = false;
        swap();
    }

    // ------------------------------------------------------------------ Zeitquellen (Sources.php)

    const kinds = { preset: 'Vorlage', pool: 'Pool', server: 'Einzelner Server' };
    const source = { isNew: true, id: null, kind: 'preset', used: [] };

    const dialog = () => document.getElementById('source-dialog');
    const presets = () => JSON.parse(dialog()?.dataset.presets || '[]');
    const sourceForm = () => $('[data-source-form]', dialog());

    function sourceKind(form) { return source.isNew ? form.elements.kind.value : source.kind; }
    function currentPreset(form) { return presets().find((p) => p.id === form.elements.preset.value) || null; }
    function isPool(form) { const k = sourceKind(form); return k === 'pool' || (k === 'preset' && !!currentPreset(form)?.pool); }
    function ntsPossible(form) { return sourceKind(form) !== 'preset' || !!currentPreset(form)?.nts; }
    function sourceLabel(form) {
        const name = form.elements.name.value.trim();
        if (name !== '') return name;
        return sourceKind(form) === 'preset' ? currentPreset(form)?.name || form.elements.preset.value : form.elements.address.value.trim();
    }

    // updateSource: what the dialog shows for the kind and preset
    function updateSource(form) {
        const kind = sourceKind(form);
        for (const el of $$('[data-new-only]', form)) el.hidden = !source.isNew;
        for (const el of $$('[data-edit-only]', form)) el.hidden = source.isNew;
        for (const el of $$('[data-kind-show]', form)) el.hidden = !el.dataset.kindShow.split(' ').includes(kind) || (el.hasAttribute('data-new-only') && !source.isNew);
        const p = kind === 'preset' ? currentPreset(form) : null;
        const info = $('[data-preset-info]', form);
        info.hidden = !p;
        if (p) {
            $('[data-preset-help]', info).textContent = p.help;
            $('[data-preset-servers]', info).textContent = p.servers.join(', ');
            $('[data-smear-hint]', info).hidden = !p.smear;
        }
        const pool = kind === 'pool';
        $('[data-address-label]', form).textContent = pool ? 'Pool-Name' : 'Name oder IP-Adresse';
        form.elements.address.placeholder = pool ? 'de.pool.ntp.org' : 'time.example.com';
        $('[data-address-help]', form).textContent = pool
            ? 'z. B. de.pool.ntp.org. chrony nutzt mehrere Server des Pools.'
            : 'z. B. ptbtime1.ptb.de oder 192.0.2.1. Nicht die Adresse dieses Zeitservers.';
        $('[data-pool-only]', form).hidden = !isPool(form);
        const nts = $('[data-nts-only]', form);
        nts.hidden = !ntsPossible(form);
        if (nts.hidden) form.elements.nts.checked = false;
    }

    function fillPresets(form, selected) {
        const list = presets();
        const select = form.elements.preset;
        select.replaceChildren(...list.map((p) => {
            const taken = source.used.includes(p.id) && p.id !== selected;
            const o = new Option(p.name + (taken ? ' – schon eingetragen' : ''), p.id);
            o.disabled = taken;
            return o;
        }));
        if (list.length === 0) select.append(new Option('Keine Vorlagen', ''));
        select.value = selected;
    }

    function openSource(form, title, submit) {
        clearErrors(form);
        $('[data-general]', form).hidden = true;
        $('[data-form-test]', form).hidden = true;
        document.getElementById('source-dialog-title').textContent = title;
        $('[data-save-source]', form).textContent = submit;
        updateSource(form);
        const d = dialog();
        delete d.dataset.dirty;
        d.showModal();
    }

    function resetSource(form) {
        form.reset();
        const f = form.elements;
        f.iburst.checked = true;
        f.enabled.checked = true;
        f.max_sources.value = '4';
        f.min_poll.value = '6';
        f.max_poll.value = '10';
    }

    async function createSource(button) {
        await busy(button, async () => {
            try {
                const list = await api('/api/sources');
                source.used = (list.items || []).filter((s) => s.kind === 'preset').map((s) => s.preset);
            } catch (e) { fail(e); return; }
            const form = sourceForm();
            resetSource(form);
            source.isNew = true;
            source.id = null;
            const free = presets().find((p) => !source.used.includes(p.id));
            form.elements.kind.value = free ? 'preset' : 'pool';
            fillPresets(form, free ? free.id : '');
            openSource(form, 'Zeitquelle hinzufügen', 'Hinzufügen');
        });
    }

    async function editSource(id) {
        let s;
        try { s = await api('/api/sources/' + id); } catch (e) { fail(e); return; }
        const form = sourceForm();
        resetSource(form);
        source.isNew = false;
        source.id = id;
        source.kind = s.kind || 'server';
        source.used = [];
        fillPresets(form, s.preset || '');
        const f = form.elements;
        f.kind.value = source.kind;
        f.address.value = s.address || '';
        f.name.value = s.name || '';
        f.nts.checked = !!s.nts;
        f.iburst.checked = s.iburst !== false;
        f.prefer.checked = !!s.prefer;
        f.max_sources.value = String(s.max_sources || 4);
        f.min_poll.value = String(s.min_poll ?? 6);
        f.max_poll.value = String(s.max_poll ?? 10);
        f.enabled.checked = s.enabled !== false;
        const p = currentPreset(form);
        $('[data-kind-text]', form).textContent = 'Art: ' + (kinds[source.kind] || source.kind) +
            (source.kind === 'preset' && p ? ' „' + p.name + '“' : '') + '. Art und Vorlage lassen sich nicht ändern.';
        openSource(form, 'Zeitquelle „' + sourceLabel(form) + '“', 'Speichern');
    }

    function sourceBody(form) {
        const f = form.elements;
        const kind = sourceKind(form);
        const b = {};
        if (source.isNew) {
            b.kind = kind;
            if (kind === 'preset') b.preset = f.preset.value;
        }
        if (kind !== 'preset') b.address = f.address.value.trim().toLowerCase().replace(/\.$/, '');
        Object.assign(b, { name: f.name.value.trim(), nts: f.nts.checked, iburst: f.iburst.checked, prefer: f.prefer.checked });
        if (isPool(form)) b.max_sources = int(f.max_sources.value);
        return Object.assign(b, { min_poll: int(f.min_poll.value), max_poll: int(f.max_poll.value), enabled: f.enabled.checked });
    }

    async function saveSource(form, button) {
        clearErrors(form);
        const general = $('[data-general]', form);
        general.hidden = true;
        const label = sourceLabel(form);
        await busy(button, async () => {
            try {
                if (source.isNew) {
                    await api('/api/sources', { method: 'POST', body: sourceBody(form) });
                    toast('success', 'Zeitquelle „' + label + '“ angelegt. chrony fragt sie gleich ab.');
                } else {
                    await api('/api/sources/' + source.id, { method: 'PUT', body: sourceBody(form) });
                    toast('success', 'Zeitquelle „' + label + '“ gespeichert.');
                }
                delete dialog().dataset.dirty;
                dialog().close();
                swap();
            } catch (e) {
                const fields = e?.status === 422 && e.data?.fields;
                let shown = false;
                if (fields) for (const [k, v] of Object.entries(fields)) shown = fieldError(form, k, v) || shown;
                if (!shown) {
                    general.firstElementChild.textContent = e?.message || 'PK95 Time antwortet nicht.';
                    general.hidden = false;
                }
            }
        });
    }

    function testText(r, host) {
        if (!r.ok) return host + ': ' + (r.message || 'antwortet nicht.');
        return host + ' antwortet' + (r.address && r.address !== host ? ' (' + r.address + ')' : '') + ': Stratum ' + (r.stratum || 0) +
            ', Abweichung ' + signedMs(r.offset_ms) + ', Laufzeit ' + ms(r.delay_ms || 0) + (r.nts ? ', mit NTS' : '') + '.' + (r.message ? ' ' + r.message : '');
    }

    async function testForm(form, button) {
        clearErrors(form);
        const out = $('[data-form-test]', form);
        out.hidden = true;
        const address = sourceKind(form) === 'preset' ? currentPreset(form)?.servers?.[0] || '' : form.elements.address.value.trim().toLowerCase();
        if (address === '') {
            fieldError(form, 'address', 'Bitte einen Namen oder eine IP-Adresse angeben.');
            return;
        }
        await busy(button, async () => {
            try {
                const r = await api('/api/sources/test', { method: 'POST', body: { address, nts: form.elements.nts.checked } });
                out.firstElementChild.className = 'pk-state pk-state--' + (r.ok ? 'green' : 'red');
                out.firstElementChild.textContent = testText(r, address);
                out.dataset.testResult = r.ok ? 'ok' : 'failed';
                out.hidden = false;
            } catch (e) { fail(e, form); }
        });
    }

    async function testSource(button) {
        await busy(button, async () => {
            try {
                const s = await api('/api/sources/' + button.dataset.sourceTest);
                const address = s.kind === 'preset' ? presets().find((p) => p.id === s.preset)?.servers?.[0] || '' : s.address || '';
                if (address === '') return;
                const r = await api('/api/sources/test', { method: 'POST', body: { address, nts: !!s.nts } });
                toast(r.ok ? 'success' : 'error', testText(r, address));
            } catch (e) { fail(e); }
        });
    }

    async function toggleSource(sw) {
        const on = sw.getAttribute('aria-checked') === 'true';
        const name = sw.dataset.name;
        const err = $('[data-row-error]', sw.closest('[data-source]'));
        err.hidden = true;
        sw.disabled = true;
        try {
            await api('/api/sources/' + sw.dataset.sourceToggle, { method: 'PUT', body: { enabled: on } });
            toast('success', 'Zeitquelle „' + name + '“ ' + (on ? 'eingeschaltet.' : 'ausgeschaltet.'));
            swap();
        } catch (e) {
            sw.setAttribute('aria-checked', String(!on));
            const f = e?.status === 422 ? e.data?.fields : null;
            if (f?.enabled) { err.textContent = f.enabled; err.hidden = false; } else fail(e);
        } finally {
            sw.disabled = false;
        }
    }

    async function deleteSource(button) {
        const name = button.dataset.name;
        const yes = await ui().confirm({ title: 'Zeitquelle „' + name + '“ löschen?', text: 'PK95 Time fragt diese Quelle danach nicht mehr ab.', button: 'Löschen' });
        if (!yes) return;
        try {
            await api('/api/sources/' + button.dataset.sourceDelete, { method: 'DELETE' });
            toast('success', 'Zeitquelle „' + name + '“ gelöscht.');
            swap();
        } catch (e) { fail(e); }
    }

    // ------------------------------------------------------------------ passkeys (passkeys.go)

    const b64 = (s) => Uint8Array.from(atob(s.replace(/-/g, '+').replace(/_/g, '/').padEnd(Math.ceil(s.length / 4) * 4, '=')), (c) => c.charCodeAt(0)).buffer;
    const enc = (buf) => btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g, '-').replace(/\//g, '_').replace(/=/g, '');
    const webauthn = () => window.isSecureContext && typeof window.PublicKeyCredential === 'function';
    const aborted = (e) => ['NotAllowedError', 'AbortError'].includes(e?.name);

    async function createCredential(o) {
        const c = await navigator.credentials.create({ publicKey: { ...o, challenge: b64(o.challenge), user: { ...o.user, id: b64(o.user.id) },
            excludeCredentials: (o.excludeCredentials || []).map((x) => ({ ...x, id: b64(x.id) })) } });
        return { id: c.id, rawId: enc(c.rawId), type: c.type, authenticatorAttachment: c.authenticatorAttachment || undefined,
            clientExtensionResults: c.getClientExtensionResults(),
            response: { attestationObject: enc(c.response.attestationObject), clientDataJSON: enc(c.response.clientDataJSON),
                transports: c.response.getTransports ? c.response.getTransports() : undefined } };
    }

    async function getCredential(o) {
        const allow = (o.allowCredentials || []).map((x) => ({ ...x, id: b64(x.id) }));
        const c = await navigator.credentials.get({ publicKey: { ...o, challenge: b64(o.challenge), allowCredentials: allow.length ? allow : undefined } });
        return { id: c.id, rawId: enc(c.rawId), type: c.type, authenticatorAttachment: c.authenticatorAttachment || undefined,
            clientExtensionResults: c.getClientExtensionResults(),
            response: { authenticatorData: enc(c.response.authenticatorData), clientDataJSON: enc(c.response.clientDataJSON),
                signature: enc(c.response.signature), userHandle: c.response.userHandle ? enc(c.response.userHandle) : undefined } };
    }

    function explain(e, fallback) {
        if (e?.name === 'InvalidStateError') return 'Auf diesem Gerät gibt es schon einen Passkey für dein Konto.';
        if (e instanceof ApiError) {
            if (e.status === 403 && e.message) return e.message;
            if (e.status === 401 || e.status === 403) return 'Die Sitzung ist abgelaufen. Bitte lade die Seite neu.';
            if (e.status === 429) return 'Zu viele Versuche. Bitte warte einen Moment.';
            if (e.status === 422) return e.message || fallback;
            if (e.status === 0) return e.message;
            return 'Die App hat nicht richtig geantwortet. Bitte versuche es noch einmal.';
        }
        return 'Das hat nicht geklappt. Bitte versuche es noch einmal.';
    }

    function showError(el, text) {
        el.textContent = text;
        el.hidden = !text;
    }

    // the login page: "Mit Passkey anmelden" only when the app offers passkeys
    async function passkeyLogin(box) {
        if (box.dataset.ready || !webauthn()) return;
        box.dataset.ready = '1';
        try { await api('/login/passkey/options'); } catch { return; }
        box.hidden = false;
        const err = $('[data-passkey-error]', box);
        $('[data-passkey-signin]', box).addEventListener('click', (e) => busy(e.currentTarget, async () => {
            showError(err, '');
            try {
                const { options } = await api('/login/passkey/options');
                const credential = await getCredential(options);
                const { redirect } = await api('/login/passkey', { method: 'POST', body: { credential, remember: !!$('#remember_me')?.checked } });
                location.assign(redirect || '/');
            } catch (x) {
                if (!aborted(x)) showError(err, explain(x, 'Dieser Passkey gilt hier nicht (mehr). Melde dich mit deinem Passwort an und lege ihn neu an.'));
            }
        }));
    }

    const when = (s) => (s ? new Date(s * 1000).toLocaleString('de-DE', { day: '2-digit', month: '2-digit', year: 'numeric', hour: '2-digit', minute: '2-digit' }) : '');

    // the passkeys page: list, add (after the password when the app asks for it), remove
    function passkeyPage(box) {
        if (box.dataset.ready) return;
        box.dataset.ready = '1';
        const list = $('[data-passkey-list]', box);
        const body = $('[data-passkeys-body]', box);
        const err = $('[data-passkey-error]', box);
        const add = $('[data-passkey-add]', box);
        const confirmForm = $('[data-passkey-confirm]', box);
        const hint = $('[data-passkey-hint]', box);
        let reason = !window.isSecureContext ? 'Passkeys brauchen eine Adresse mit HTTPS. Öffne die App über ihre Domain.'
            : !webauthn() ? 'Dieser Browser unterstützt keine Passkeys.' : '';
        let available = true;
        let pending = null;

        const render = (items) => {
            $('[data-passkeys-loading]', box).hidden = true;
            list.replaceChildren(...items.map((p) => {
                const li = document.createElement('li');
                li.dataset.passkey = p.id;
                li.innerHTML = '<svg class="pk-icon" aria-hidden="true"><use href="' + sprite() + '#key"/></svg><div><b></b><small></small></div>' +
                    '<button type="button" class="pk-iconbtn pk-iconbtn--red" data-pk-tip="Entfernen"><svg class="pk-icon" aria-hidden="true"><use href="' + sprite() + '#trash"/></svg></button>';
                li.querySelector('b').textContent = p.name;
                li.querySelector('small').textContent = [p.authenticator, p.created_at ? 'angelegt ' + when(p.created_at) : '',
                    p.last_used_at ? 'zuletzt benutzt ' + when(p.last_used_at) : 'noch nicht benutzt'].filter(Boolean).join(' · ');
                const button = li.querySelector('button');
                button.setAttribute('aria-label', 'Passkey ' + p.name + ' entfernen');
                button.addEventListener('click', () => remove(p, button));
                return li;
            }));
            list.hidden = items.length === 0;
            body.hidden = false;
            $('[data-passkey-empty]', box).hidden = items.length > 0 || !available || !!reason;
            hint.hidden = !reason;
            hint.firstElementChild.textContent = reason;
            add.hidden = !available || !!reason || !!pending;
        };
        const load = async () => {
            try {
                render(await api('/account/passkeys'));
            } catch (e) {
                if (e instanceof ApiError && e.status === 404) {
                    available = false;
                    reason = e.message || 'Passkeys sind hier nicht eingerichtet: Die App braucht dafür ihre Adresse mit HTTPS (PK95_UI_URL).';
                } else showError(err, explain(e, ''));
                render([]);
            }
        };
        const run = async (fn, button) => busy(button, async () => {
            showError(err, '');
            try {
                const text = await fn();
                await load();
                toast('success', text);
            } catch (e) {
                if (e instanceof ApiError && e.status === 423) {
                    pending = fn;
                    add.hidden = true;
                    confirmForm.hidden = false;
                    confirmForm.elements.password.focus();
                } else if (!aborted(e)) showError(err, explain(e, 'Der Passkey ließ sich nicht anlegen. Bitte versuche es noch einmal.'));
            }
        });
        const remove = async (p, button) => {
            const yes = await ui().confirm({ title: 'Passkey „' + p.name + '“ entfernen?', button: 'Entfernen',
                text: 'Mit „' + p.name + '“ kannst du dich danach nicht mehr anmelden. Den Eintrag auf deinem Gerät löschst du dort selbst.' });
            if (yes) run(async () => { await api('/account/passkeys/' + encodeURIComponent(p.id), { method: 'DELETE' }); return 'Passkey entfernt.'; }, button);
        };
        add.addEventListener('submit', (e) => {
            e.preventDefault();
            const name = add.elements.name.value.trim();
            if (name === '') { showError(err, 'Bitte gib dem Passkey einen Namen.'); return; }
            run(async () => {
                const { options } = await api('/account/passkeys/options');
                const credential = await createCredential(options);
                await api('/account/passkeys', { method: 'POST', body: { name, credential } });
                add.reset();
                return 'Passkey hinzugefügt. Du kannst dich ab jetzt damit anmelden.';
            }, e.submitter);
        });
        const closeConfirm = () => {
            confirmForm.reset();
            confirmForm.hidden = true;
            pending = null;
            add.hidden = !available || !!reason;
        };
        confirmForm.addEventListener('submit', (e) => {
            e.preventDefault();
            busy(e.submitter, async () => {
                showError(err, '');
                try {
                    await api('/account/confirm', { method: 'POST', body: { password: confirmForm.elements.password.value } });
                } catch (x) { showError(err, explain(x, 'Das Passwort ist falsch.')); return; }
                const fn = pending;
                closeConfirm();
                await run(fn, null);
            });
        });
        $('[data-passkey-cancel]', box).addEventListener('click', () => { closeConfirm(); showError(err, ''); });
        load();
    }

    // ------------------------------------------------------------------ clicks and forms

    document.addEventListener('click', (e) => {
        const hit = (sel) => e.target.closest?.(sel);
        let el;
        if ((el = hit('[data-create-source]'))) createSource(el);
        else if ((el = hit('[data-source-edit]'))) editSource(el.dataset.sourceEdit);
        else if ((el = hit('[data-source-test]'))) testSource(el);
        else if ((el = hit('[data-source-delete]'))) deleteSource(el);
        else if ((el = hit('[data-test-form]'))) testForm(el.form, el);
        else if ((el = hit('[data-ip-check]'))) checkAddress(el);
        else if ((el = hit('[data-clear-counters]'))) clearCounters();
        else if ((el = hit('[data-search-clear]'))) { const s = $('[data-client-search]'); if (s) s.value = ''; search(''); }
        else if ((el = hit('[data-open-wizard]'))) showWizard(true);
        else if ((el = hit('[data-wizard-close]'))) showWizard(false);
        else if ((el = hit('[data-remove-network]'))) removeNetwork(el);
    });

    document.addEventListener('pk-change', (e) => {
        const sw = e.target.closest?.('[data-source-toggle]');
        if (sw) toggleSource(sw);
    });

    document.addEventListener('change', (e) => {
        const form = e.target.closest?.('[data-source-form]');
        if (!form) return;
        if (e.target.name === 'kind') form.elements.nts.checked = false;
        if (e.target.name === 'kind' || e.target.name === 'preset') updateSource(form);
    });

    document.addEventListener('keydown', (e) => {
        if (e.key === 'Escape' && e.target.matches?.('[data-client-search]') && e.target.value !== '') {
            e.target.value = '';
            search('');
        }
    });

    document.addEventListener('submit', (e) => {
        const form = e.target;
        const run = (fn) => { e.preventDefault(); fn(form, e.submitter); };
        if (form.matches('[data-network-form]')) run(saveNetwork);
        else if (form.matches('[data-server-form]')) run(saveServer);
        else if (form.matches('[data-settings-form]')) run(saveSettings);
        else if (form.matches('[data-dns-form]')) run(saveDnsName);
        else if (form.matches('[data-source-form]')) run(saveSource);
    });

    // ------------------------------------------------------------------ start

    function startPage() {
        $$('[data-network-form]').forEach(networkForm);
        $$('[data-passkey-login]').forEach(passkeyLogin);
        $$('[data-passkeys]').forEach(passkeyPage);
    }

    startPage();
    scheduleRefresh();
})();
