// Pure transforms for level series, shared by the chart and the node tests.
// Attaches to window for the browser and module.exports for `node --test`, so
// the same code that draws the line is what the tests exercise.
(function (root) {
    'use strict';

    // A gap longer than this many seconds restarts the average window: carrying
    // a level across a long hole draws a smooth line over data that never existed.
    var MOVING_AVERAGE_GAP_SECONDS = 60;

    function measureNumber(raw) {
        if (typeof raw === 'number') return raw;
        if (raw != null && typeof raw === 'object' && typeof raw.value === 'number') return raw.value;
        if (raw != null && raw !== '') return Number(raw);
        return NaN;
    }

    function measureTime(raw) {
        var ts = typeof raw === 'number' ? raw : parseFloat(raw);
        return Number.isFinite(ts) ? (ts < 1e12 ? ts : ts / 1000) : NaN;
    }

    // A null sample is a real gap: it is skipped for output, and a gap longer
    // than MOVING_AVERAGE_GAP_SECONDS clears the window so the average does not
    // bridge the hole.
    function movingAverage(times, values, windowSize, dropWarmup) {
        var out = new Array(values.length).fill(null);
        var win = [];
        var sum = 0;
        var lastTime = NaN;
        for (var i = 0; i < values.length; i++) {
            var t = times && i < times.length ? measureTime(times[i]) : NaN;
            if (Number.isFinite(t) && Number.isFinite(lastTime) && (t - lastTime) > MOVING_AVERAGE_GAP_SECONDS) {
                win.length = 0;
                sum = 0;
            }
            if (Number.isFinite(t)) lastTime = t;
            var n = measureNumber(values[i]);
            if (!Number.isFinite(n)) continue;
            win.push(n);
            sum += n;
            if (win.length > windowSize) sum -= win.shift();
            out[i] = (dropWarmup && win.length < windowSize) ? null : (sum / win.length);
        }
        return out;
    }

    // A time-based sliding window (MGT-014): the average over the last
    // windowSeconds of samples, not the last N samples, so a 1 Hz day and a
    // decimated day give the same average at the same timestamps.
    function movingAverageSeconds(times, values, windowSeconds, dropWarmup) {
        var out = new Array(values.length).fill(null);
        var win = []; // {t, v}
        var sum = 0;
        var startedAt = null;
        for (var i = 0; i < values.length; i++) {
            var t = times && i < times.length ? measureTime(times[i]) : NaN;
            var n = measureNumber(values[i]);
            if (!Number.isFinite(n)) continue;
            if (!Number.isFinite(t)) {
                // A NaN timestamp cannot be placed or evicted from a time
                // window; upstream points skip it too, so leave this slot empty.
                continue;
            }
            if (startedAt == null) startedAt = t;
            win.push({ t: t, v: n });
            sum += n;
            while (win.length && (t - win[0].t) > windowSeconds) {
                sum -= win.shift().v;
            }
            // The eviction loop emptied the old window and only this sample is
            // left: a gap happened, so the warm-up starts a fresh window here.
            if (win.length === 1) startedAt = t;
            var elapsed = t - startedAt;
            out[i] = (dropWarmup && elapsed < windowSeconds) ? null : (sum / win.length);
        }
        return out;
    }

    // Build the {time, value} points a level line is drawn from. The window is
    // time-based (MGT-014); null values are skipped so the line breaks.
    function levelHistoryPoints(times, values, scatter, windowSeconds, dropWarmup) {
        if (!Array.isArray(times) || !Array.isArray(values) || values.length === 0) return [];
        var n = Math.min(times.length, values.length);
        var series = scatter ? values.slice(0, n) : movingAverageSeconds(times, values.slice(0, n), windowSeconds, dropWarmup);
        var byTime = new Map();
        for (var i = 0; i < n; i++) {
            var num = measureNumber(series[i]);
            if (!Number.isFinite(num)) continue;
            var ts = measureTime(times[i]);
            if (!Number.isFinite(ts)) continue;
            byTime.set(Math.floor(ts), num);
        }
        var out = [];
        byTime.forEach(function (value, time) { out.push({ time: time, value: value }); });
        return out;
    }

    var api = {
        MOVING_AVERAGE_GAP_SECONDS: MOVING_AVERAGE_GAP_SECONDS,
        movingAverage: movingAverage,
        movingAverageSeconds: movingAverageSeconds,
        levelHistoryPoints: levelHistoryPoints
    };

    if (typeof module !== 'undefined' && module.exports) {
        module.exports = api;
    }
    if (root) {
        root.LevelTransforms = api;
    }
})(typeof window !== 'undefined' ? window : null);
