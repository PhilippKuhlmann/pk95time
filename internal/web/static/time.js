// PK95 Time: the Alpine parts of the pages (loaded before pk95.js, registered on alpine:init).
// The pages render on the server from the API; actions call /api/* with the session cookie and
// the CSRF token (pk95.api), then reload the page part [data-page] (swap) and show a notice.
(() => {
    'use strict';

    // ------------------------------------------------------------------ demo (PK95_DEMO=1)

    // What the demo refuses (403 "In der Demo nicht möglich.") becomes a toast. The API pages
    // show the message through fail(); the kit's passkey form (pk95.js) would read a 403 as an
    // expired session, so for /account/* the request ends like a cancelled passkey prompt,
    // which the form passes over silently.
    const DEMO_LOCKED = 'In der Demo nicht möglich.';
    if (document.body?.hasAttribute('data-demo')) {
        const fetch = window.fetch.bind(window);
        window.fetch = async (input, init) => {
            const res = await fetch(input, init);
            const url = new URL(input instanceof Request ? input.url : String(input), location.href);
            if (res.status === 403 && url.origin === location.origin && url.pathname.startsWith('/account/')) {
                const data = await res.clone().json().catch(() => null);
                if (data?.error === DEMO_LOCKED) {
                    window.pk95?.notice('error', DEMO_LOCKED);
                    throw new DOMException(DEMO_LOCKED, 'AbortError');
                }
            }
            return res;
        };
    }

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
    const signedMs = (v) => (v === null || v === undefined ? '–' : (v < 0 ? '−' : '+') + ms(v));

    // ------------------------------------------------------------------ page swap and polling

    let loading = null;

    // swap: loads url and replaces [data-page]; the focused field keeps its focus and caret.
    async function swap(url) {
        const target = url || location.pathname + location.search;
        loading?.abort();
        const ctl = new AbortController();
        loading = ctl;
        let res;
        try {
            res = await fetch(target, { credentials: 'same-origin', headers: { Accept: 'text/html' }, signal: ctl.signal });
        } catch (e) {
            if (e.name !== 'AbortError') console.warn('PK95 Time: Seite nicht geladen', e);
            return;
        } finally {
            if (loading === ctl) loading = null;
        }
        if (res.redirected && new URL(res.url).pathname === '/login') {
            location.href = '/login';
            return;
        }
        if (!res.ok) return;
        const doc = new DOMParser().parseFromString(await res.text(), 'text/html');
        const next = doc.querySelector('[data-page]');
        const now = document.querySelector('[data-page]');
        if (!next || !now) return;
        const active = document.activeElement;
        const id = active && now.contains(active) ? active.id : '';
        const sel = id && 'selectionStart' in active ? [active.selectionStart, active.selectionEnd] : null;
        document.title = doc.title;
        now.replaceWith(document.adoptNode(next));
        if (id) {
            const el = document.getElementById(id);
            if (el) {
                el.focus();
                if (sel) try { el.setSelectionRange(...sel); } catch { /* not a text field */ }
            }
        }
    }

    // busy: a dialog, a confirmation or a focused field on the page: no refresh now.
    function busy() {
        if (document.hidden || window.Alpine?.store('confirm')?.open) return true;
        if (document.querySelector('[data-modal]')) return true;
        const a = document.activeElement;
        return !!(a && a.closest('[data-page]') && a.matches('input, select, textarea'));
    }

    // links that change only the query (Zeitraum, Fenster): swap instead of a full load
    document.addEventListener('click', (e) => {
        const a = e.target.closest('a[data-swap]');
        if (!a || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
        e.preventDefault();
        history.pushState(null, '', a.href);
        swap(a.href);
    });
    window.addEventListener('popstate', () => swap());

    // the answer of a failed request: field errors into errors (with prefix, mapped), the rest as a notice
    function fail(e, errors, prefix = '', map = (k) => k) {
        const fields = e?.status === 422 && e.data && typeof e.data === 'object' ? e.data.fields : null;
        if (fields && Object.keys(fields).length > 0) {
            for (const [k, v] of Object.entries(fields)) errors[prefix + map(k)] = v;
            return;
        }
        pk95.notice('error', e?.message || 'PK95 Time antwortet nicht.');
    }

    const int = (v) => (/^-?\d+$/.test(String(v).trim()) ? parseInt(String(v).trim(), 10) : String(v).trim());
    const clear = (errors) => { for (const k of Object.keys(errors)) delete errors[k]; };

    document.addEventListener('alpine:init', () => {
        const Alpine = window.Alpine;

        // ------------------------------------------------------------------ the page

        // timePage(seconds): refreshes the page every n seconds (0 = never); the actions of the clients page
        Alpine.data('timePage', (seconds = 0) => ({
            timer: null,
            init() {
                if (seconds > 0) this.timer = setInterval(() => { if (!busy()) swap(); }, seconds * 1000);
            },
            destroy() { clearInterval(this.timer); },
            search(q) {
                const u = new URL(location.href);
                q = q.trim();
                if (q) u.searchParams.set('suche', q); else u.searchParams.delete('suche');
                history.replaceState(null, '', u);
                swap(u.pathname + u.search);
            },
            clearCounters() {
                this.$store.confirm.ask({
                    title: 'Zähler zurücksetzen?',
                    text: 'Die gespeicherten Anfragen und Abweisungen aller Clients werden gelöscht. Die Statistik der Anfragen bleibt.',
                    button: 'Zurücksetzen',
                    ok: async () => {
                        try {
                            await pk95.api('/api/clients', { method: 'DELETE' });
                            pk95.notice('success', 'Zähler der Clients zurückgesetzt.');
                            swap();
                        } catch (e) { fail(e, {}); }
                    },
                });
            },
        }));

        // timeClock(ms): the clock of the host, ticking from the time of the last answer
        Alpine.data('timeClock', (at) => ({
            t: '',
            timer: null,
            init() {
                const skew = at - Date.now();
                const tick = () => { this.t = new Date(Date.now() + skew).toLocaleTimeString('de-DE'); };
                tick();
                this.timer = setInterval(tick, 1000);
            },
            destroy() { clearInterval(this.timer); },
        }));

        // ------------------------------------------------------------------ the network wizard (NetworkWizard.php)

        Alpine.data('timeNetwork', (network) => ({
            net: { ip_mode: network.ip_mode === 'existing' ? 'existing' : 'managed', ipv4: network.ipv4 || '', ipv6: network.ipv6 || '', dns_name: network.dns_name || '' },
            defaults: network.defaults || {},
            checks: {},
            errors: {},
            busy: false,
            init() {
                if (this.net.ipv4 === '') this.net.ipv4 = this.suggested(this.net.ip_mode);
            },
            hostIps(family) {
                return (this.defaults.host_ips || []).filter((ip) => (family === 6) === ip.includes(':'));
            },
            suggested(mode) {
                if (mode !== 'existing') return this.defaults.ipv4 || '';
                return 'existing_ipv4' in this.defaults ? this.defaults.existing_ipv4 || '' : this.hostIps(4)[0] || '';
            },
            modeChanged() {
                this.net.ipv4 = this.suggested(this.net.ip_mode);
                this.net.ipv6 = '';
                this.checks = {};
                delete this.errors.ipv4;
                delete this.errors.ipv6;
            },
            checkText(c) {
                return c.message || (c.ok ? 'Die Adresse ' + c.ip + ' ist frei.' : 'Die Adresse ' + c.ip + ' ist nicht frei.');
            },
            async probe(family) {
                const ip = this.net[family].trim();
                const q = new URLSearchParams({ ip, mode: this.net.ip_mode });
                try {
                    const r = await pk95.api('/api/network/check?' + q);
                    this.checks[family] = { ip: r.ip || ip, ok: !!r.ok, port_in_use: !!r.port_in_use, message: r.message || '' };
                    return this.checks[family];
                } catch (e) {
                    fail(e, this.errors, '', (k) => (k === 'ip' ? family : k));
                    return null;
                }
            },
            async check(family) {
                delete this.errors[family];
                if (this.net[family].trim() === '') {
                    this.errors[family] = 'Bitte eine Adresse angeben.';
                    return;
                }
                this.busy = true;
                await this.probe(family);
                this.busy = false;
            },
            async save() {
                clear(this.errors);
                const mode = this.net.ip_mode === 'existing' ? 'existing' : 'managed';
                const ipv4 = this.net.ipv4.trim();
                const ipv6 = this.net.ipv6.trim();
                const dns = this.net.dns_name.trim().toLowerCase().replace(/\.$/, '');
                if (!/^(\d{1,3}\.){3}\d{1,3}$/.test(ipv4) || ipv4.split('.').some((n) => Number(n) > 255)) {
                    this.errors.ipv4 = 'Bitte eine IPv4-Adresse angeben.';
                }
                if (ipv6 !== '' && !/^[0-9a-fA-F:.]+$/.test(ipv6)) {
                    this.errors.ipv6 = 'Bitte eine IPv6-Adresse angeben oder das Feld leer lassen.';
                }
                if (Object.keys(this.errors).length > 0) return;
                this.busy = true;
                try {
                    const current = await pk95.api('/api/network');
                    // check the addresses that change before the app touches the network
                    for (const [family, ip] of [['ipv4', ipv4], ['ipv6', ipv6]]) {
                        if (ip === '' || (current[family] === ip && current.ip_mode === mode)) continue;
                        const c = await this.probe(family);
                        if (c === null) return;
                        if (!c.ok) this.errors[family] = c.message || 'Die Adresse ist nicht frei.';
                    }
                    if (Object.keys(this.errors).length > 0) return;
                    await pk95.api('/api/network', { method: 'PUT', body: { ip_mode: mode, ipv4, ipv6, dns_name: dns } });
                    const changed = current.ipv4 !== ipv4 || current.ipv6 !== ipv6 || current.ip_mode !== mode;
                    pk95.notice('success', changed
                        ? 'Adresse gespeichert. chronyd startet neu, nach wenigen Sekunden antwortet der Zeitserver auf ' + ipv4 + '.'
                        : 'DNS-Name gespeichert.');
                    this.$dispatch('time-wizard-close');
                    swap();
                } catch (e) {
                    fail(e, this.errors);
                } finally {
                    this.busy = false;
                }
            },
        }));

        // ------------------------------------------------------------------ Zeitquellen (Sources.php)

        const kinds = { preset: 'Vorlage', pool: 'Pool', server: 'Einzelner Server' };
        const blank = () => ({ kind: 'preset', preset: '', address: '', name: '', nts: false, iburst: true, prefer: false,
            max_sources: '4', min_poll: '6', max_poll: '10', enabled: true });

        Alpine.data('timeSources', (presets) => ({
            presets: presets || [],
            usedPresets: [],
            open: false,
            isNew: true,
            id: null,
            form: blank(),
            errors: {},
            rowErrors: {},
            general: '',
            busy: false,
            testing: false,
            tested: null,
            timer: null,
            init() {
                this.timer = setInterval(() => { if (!busy() && !this.open && !this.busy && !this.tested) swap(); }, 30000);
            },
            destroy() { clearInterval(this.timer); },
            ms, signedMs,
            kindLabel(k) { return kinds[k] || k; },
            preset() { return this.presets.find((p) => p.id === this.form.preset) || null; },
            used(id) { return this.usedPresets.includes(id); },
            isPool() { return this.form.kind === 'pool' || (this.form.kind === 'preset' && !!this.preset()?.pool); },
            ntsPossible() { return this.form.kind !== 'preset' || !!this.preset()?.nts; },
            label(f) {
                if ((f.name || '').trim() !== '') return f.name.trim();
                return f.kind === 'preset' ? this.preset()?.name || f.preset : f.address;
            },
            async create() {
                try {
                    const list = await pk95.api('/api/sources');
                    this.usedPresets = (list.items || []).filter((s) => s.kind === 'preset').map((s) => s.preset);
                } catch (e) { fail(e, {}); return; }
                this.errors = {};
                this.general = '';
                this.tested = null;
                this.form = blank();
                const free = this.presets.find((p) => !this.used(p.id));
                if (free) this.form.preset = free.id; else this.form.kind = 'pool';
                this.isNew = true;
                this.id = null;
                this.open = true;
            },
            async edit(id) {
                let s;
                try { s = await pk95.api('/api/sources/' + id); } catch (e) { fail(e, {}); return; }
                this.errors = {};
                this.general = '';
                this.tested = null;
                this.form = {
                    kind: s.kind || 'server', preset: s.preset || '', address: s.address || '', name: s.name || '',
                    nts: !!s.nts, iburst: s.iburst !== false, prefer: !!s.prefer, max_sources: String(s.max_sources || 4),
                    min_poll: String(s.min_poll ?? 6), max_poll: String(s.max_poll ?? 10), enabled: s.enabled !== false,
                };
                this.isNew = false;
                this.id = id;
                this.open = true;
            },
            kindChanged() { this.form.nts = false; this.errors = {}; },
            presetChanged() { if (!this.preset()?.nts) this.form.nts = false; },
            cancel() { this.open = false; this.errors = {}; this.general = ''; },
            body() {
                const f = this.form;
                const b = {};
                if (this.isNew) {
                    b.kind = f.kind;
                    if (f.kind === 'preset') b.preset = f.preset;
                }
                if (f.kind !== 'preset') b.address = f.address.trim().toLowerCase().replace(/\.$/, '');
                Object.assign(b, { name: f.name.trim(), nts: !!f.nts, iburst: !!f.iburst, prefer: !!f.prefer });
                if (this.isPool()) b.max_sources = int(f.max_sources);
                return Object.assign(b, { min_poll: int(f.min_poll), max_poll: int(f.max_poll), enabled: !!f.enabled });
            },
            async save() {
                this.errors = {};
                this.general = '';
                const label = this.label(this.form);
                this.busy = true;
                try {
                    if (this.isNew) {
                        await pk95.api('/api/sources', { method: 'POST', body: this.body() });
                        pk95.notice('success', 'Zeitquelle „' + label + '“ angelegt. chrony fragt sie gleich ab.');
                    } else {
                        await pk95.api('/api/sources/' + this.id, { method: 'PUT', body: this.body() });
                        pk95.notice('success', 'Zeitquelle „' + label + '“ gespeichert.');
                    }
                    this.open = false;
                    swap();
                } catch (e) {
                    if (e?.status === 422 && e.data?.fields) {
                        fail(e, this.errors);
                        if (Object.keys(this.errors).length === 0) this.general = e.message;
                    } else {
                        this.general = e?.message || 'PK95 Time antwortet nicht.';
                    }
                } finally {
                    this.busy = false;
                }
            },
            async toggle(id, enabled, name) {
                delete this.rowErrors[id];
                this.busy = true;
                try {
                    await pk95.api('/api/sources/' + id, { method: 'PUT', body: { enabled: !enabled } });
                    pk95.notice('success', 'Zeitquelle „' + name + '“ ' + (enabled ? 'ausgeschaltet.' : 'eingeschaltet.'));
                    swap();
                } catch (e) {
                    const f = e?.status === 422 ? e.data?.fields : null;
                    if (f?.enabled) this.rowErrors[id] = f.enabled; else fail(e, {});
                } finally {
                    this.busy = false;
                }
            },
            remove(id, name) {
                this.$store.confirm.ask({
                    title: 'Zeitquelle löschen?',
                    text: 'PK95 Time fragt „' + name + '“ nicht mehr ab.',
                    button: 'Löschen',
                    ok: async () => {
                        try {
                            await pk95.api('/api/sources/' + id, { method: 'DELETE' });
                            pk95.notice('success', 'Zeitquelle „' + name + '“ gelöscht.');
                            swap();
                        } catch (e) { fail(e, {}); }
                    },
                });
            },
            async test(id) {
                let s;
                try { s = await pk95.api('/api/sources/' + id); } catch (e) { fail(e, {}); return; }
                const address = s.kind === 'preset' ? this.presets.find((p) => p.id === s.preset)?.servers?.[0] || '' : s.address || '';
                await this.probe(address, !!s.nts, s.name || address, null);
            },
            async testForm() {
                delete this.errors.address;
                const address = this.form.kind === 'preset' ? this.preset()?.servers?.[0] || '' : this.form.address.trim().toLowerCase();
                if (address === '') {
                    this.errors.address = 'Bitte einen Namen oder eine IP-Adresse angeben.';
                    return;
                }
                await this.probe(address, !!this.form.nts, address, this.errors);
            },
            async probe(address, nts, label, errors) {
                this.tested = null;
                if (address === '') return;
                this.testing = true;
                try {
                    const r = await pk95.api('/api/sources/test', { method: 'POST', body: { address, nts } });
                    this.tested = Object.assign({ label, host: address }, r);
                } catch (e) {
                    fail(e, errors || {});
                } finally {
                    this.testing = false;
                }
            },
        }));

        // ------------------------------------------------------------------ Einstellungen (Settings.php)

        const sections = { access: ['enabled', 'allow', 'deny'], ratelimit: ['ratelimit'], local: ['local'] };
        const serverNotices = { access: 'Zugriff gespeichert.', ratelimit: 'Ratenlimit gespeichert.', local: 'Rückfallebene gespeichert.' };
        const settingKeys = ['min_sources', 'offset_warn_ms', 'unsync_grace_minutes', 'source_unreachable_minutes', 'stats_days'];

        const serverToForm = (v) => {
            const r = v.ratelimit || {};
            const l = v.local || {};
            return {
                enabled: !!v.enabled,
                allow: (v.allow || []).join('\n'),
                deny: (v.deny || []).join('\n'),
                ratelimit: { enabled: !!r.enabled, interval: String(r.interval ?? 3), burst: String(r.burst ?? 8), leak: String(r.leak ?? 2) },
                local: { enabled: !!l.enabled, stratum: String(l.stratum ?? 10), orphan: !!l.orphan },
            };
        };
        const lines = (text) => String(text || '').split(/[\s,]+/).map((x) => x.trim()).filter((x) => x !== '');
        const serverToApi = (f) => ({
            enabled: !!f.enabled,
            allow: lines(f.allow),
            deny: lines(f.deny),
            ratelimit: { enabled: !!f.ratelimit.enabled, interval: int(f.ratelimit.interval), burst: int(f.ratelimit.burst), leak: int(f.ratelimit.leak) },
            local: { enabled: !!f.local.enabled, stratum: int(f.local.stratum), orphan: !!f.local.orphan },
        });
        const settingsToForm = (v) => {
            const s = { resolve_client_names: !!v.resolve_client_names };
            for (const k of settingKeys) s[k] = String(v[k] ?? '');
            return s;
        };

        Alpine.data('timeSettings', (server, settings, dnsName) => ({
            server: serverToForm(server || {}),
            s: settingsToForm(settings || {}),
            dnsName: dnsName || '',
            wizardOpen: false,
            errors: {},
            busy: false,
            forget(prefix, keys) {
                for (const k of Object.keys(this.errors)) {
                    const [form, key] = k.split('.');
                    if (form === prefix && keys.includes(key)) delete this.errors[k];
                }
            },
            async saveServer(section) {
                const keys = sections[section];
                this.forget('server', keys);
                const all = serverToApi(this.server);
                const body = Object.fromEntries(keys.map((k) => [k, all[k]]));
                this.busy = true;
                try {
                    const answer = await pk95.api('/api/server', { method: 'PUT', body });
                    const form = serverToForm(answer);
                    for (const k of keys) this.server[k] = form[k];
                    pk95.notice('success', serverNotices[section] + (answer.restarted ? ' chronyd wurde neu gestartet.' : ''));
                } catch (e) {
                    fail(e, this.errors, 'server.', (k) => k.replace(/^(allow|deny)\.\d+$/, '$1'));
                } finally {
                    this.busy = false;
                }
            },
            async saveSettings() {
                this.forget('s', settingKeys.concat('resolve_client_names'));
                const body = { resolve_client_names: !!this.s.resolve_client_names };
                for (const k of settingKeys) body[k] = int(this.s[k]);
                this.busy = true;
                try {
                    this.s = settingsToForm(await pk95.api('/api/settings', { method: 'PUT', body }));
                    pk95.notice('success', 'Einstellungen gespeichert.');
                } catch (e) {
                    fail(e, this.errors, 's.');
                } finally {
                    this.busy = false;
                }
            },
            async saveDnsName() {
                delete this.errors.dns_name;
                const name = this.dnsName.trim().toLowerCase().replace(/\.$/, '');
                this.busy = true;
                try {
                    const n = await pk95.api('/api/network');
                    const answer = await pk95.api('/api/network', { method: 'PUT',
                        body: { ip_mode: n.ip_mode || 'managed', ipv4: n.ipv4 || '', ipv6: n.ipv6 || '', dns_name: name } });
                    this.dnsName = answer.dns_name ?? name;
                    pk95.notice('success', name === '' ? 'DNS-Name entfernt.' : 'DNS-Name gespeichert.');
                    swap();
                } catch (e) {
                    fail(e, this.errors);
                } finally {
                    this.busy = false;
                }
            },
            removeNetwork(text) {
                this.$store.confirm.ask({
                    title: 'Adresse entfernen?',
                    text,
                    button: 'Entfernen',
                    ok: async () => {
                        try {
                            await pk95.api('/api/network', { method: 'DELETE' });
                            pk95.notice('success', 'Adresse entfernt. PK95 Time gleicht nur noch die Uhr ab und beantwortet keine Anfragen.');
                            swap();
                        } catch (e) { fail(e, {}); }
                    },
                });
            },
        }));
    });
})();
