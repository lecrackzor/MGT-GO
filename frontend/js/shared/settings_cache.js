// Settings kept in localStorage or broadcast between windows must never carry
// API keys. Older caches could retain either key; redact both and report whether
// the stored cache needs rewriting.
export function settingsWithoutKey(settings) {
    if (!settings || typeof settings !== 'object') {
        return settings;
    }
    const copy = { ...settings };
    if (typeof copy.APITKey === 'string' && copy.APITKey.length > 0) {
        copy.HasAPIKey = true;
    }
    if (typeof copy.NinjaAPIKey === 'string' && copy.NinjaAPIKey.length > 0) {
        copy.HasNinjaAPIKey = true;
    }
    delete copy.APITKey;
    delete copy.NinjaAPIKey;
    return copy;
}

export function redactCachedSettings(entry) {
    if (!entry || typeof entry !== 'object' || !entry.settings || typeof entry.settings !== 'object') {
        return { entry, changed: false };
    }
    const settings = entry.settings;
    const hadKey = (typeof settings.APITKey === 'string' && settings.APITKey.length > 0) ||
        (typeof settings.NinjaAPIKey === 'string' && settings.NinjaAPIKey.length > 0);
    return {
        entry: { ...entry, settings: settingsWithoutKey(settings) },
        changed: hadKey,
    };
}
