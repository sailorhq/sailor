// gatekeep — sailor's first-party Gatekeeper validation library.
//
// This file is executed inside a sandboxed goja.Runtime (see
// cmd/sailor/handlers/gatekeeper.go) alongside every deployment's Gatekeeper
// script. It defines a curated set of validators as GLOBAL functions (no
// namespacing needed to use them) plus a small `gatekeep` namespace for
// registering custom rules and reading back accumulated failures.
//
// Deliberately written in plain ES5 (no arrow functions, classes, template
// literals, destructuring) — this file is authored by us from scratch, so
// there is no reason to take on any goja ES6-compatibility risk.
//
// The console app keeps a manually-synced copy of this exact file at
// sailor-console-app/src/utils/gatekeep.js, loaded into Monaco for
// autocomplete/hover docs. Keep both in sync by hand when editing this file.
//
// Intentionally NOT covered (documented omissions, not oversights):
//   - file/dir/filepath/image: would require filesystem access, which
//     sandboxed scripts deliberately never get.
//   - tcp*_addr/udp*_addr/unix_addr: raw socket-address parsing, low value.
//   - validateFn: a Go-specific concept (calling a Go Validate() method).
var gatekeep = (function () {
    // Sloppy-mode `this` inside a directly-invoked, receiver-less function
    // expression is the global object — an ES5-safe way to get it without
    // relying on the ES2020 `globalThis`.
    var GLOBAL = this;

    var records = [];
    var registry = {};
    var api = {};

    function record(severity, message, field) {
        var entry = { severity: severity, message: message };
        if (field !== undefined) entry.field = field;
        records.push(entry);
    }

    function safeStringify(v) {
        try {
            if (v === undefined) return 'undefined';
            if (v === null) return 'null';
            if (typeof v === 'string') return JSON.stringify(v);
            return String(v);
        } catch (e) {
            return '<unstringifiable value>';
        }
    }

    function isArray(v) {
        return Object.prototype.toString.call(v) === '[object Array]';
    }

    // fieldMessage builds a human-readable message for a field-aware
    // rule.on(...) failure, e.g. "email is required" / "email is invalid
    // (failed email)".
    function fieldMessage(name, fieldName) {
        if (name === 'required') return fieldName + ' is required';
        return fieldName + ' is invalid (failed ' + name + ')';
    }

    // defineRule wraps a raw predicate into a variadic, self-recording rule
    // function, exposes it as a bare global AND as gatekeep.<name>, and
    // registers it so extend()-defined rules work identically to built-ins.
    //
    // paramCount is how many leading arguments are the rule's own parameter
    // (e.g. `min(n, v)` has paramCount 1) versus values to check (everything
    // after the parameters — every one of those is checked independently).
    function defineRule(name, paramCount, predicate) {
        function rule() {
            var args = Array.prototype.slice.call(arguments);
            var params = args.slice(0, paramCount);
            var values = args.slice(paramCount);
            var allOk = true;
            for (var i = 0; i < values.length; i++) {
                var ok;
                try {
                    ok = !!predicate.apply(null, params.concat([values[i]]));
                } catch (e) {
                    ok = false;
                }
                if (!ok) {
                    allOk = false;
                    record('error', name + ': value ' + safeStringify(values[i]) + ' failed (argument ' + (paramCount + i + 1) + ')');
                }
            }
            return allOk;
        }

        // rule.on(fieldName, ...params, value) — same predicate as the bare
        // call, but checks exactly one value against a named field and
        // records a precise "<field> is ..." message instead of the bare
        // form's generic "argument N" one.
        //
        // This is a distinct method rather than an overload of the bare
        // call (e.g. required(value, fieldName)) because that would be
        // genuinely ambiguous: required(rs.a, rs.b) already means "check
        // both rs.a and rs.b" today, and rs.b is very often itself a plain
        // string - there's no reliable way to tell "a second value to
        // check" apart from "a field name for the first value" by shape
        // alone. A separate method sidesteps the ambiguity entirely.
        rule.on = function (fieldName) {
            var rest = Array.prototype.slice.call(arguments, 1);
            var params = rest.slice(0, paramCount);
            var value = rest[paramCount];
            var ok;
            try {
                ok = !!predicate.apply(null, params.concat([value]));
            } catch (e) {
                ok = false;
            }
            if (!ok) record('error', fieldMessage(name, fieldName), fieldName);
            return ok;
        };

        registry[name] = rule;
        GLOBAL[name] = rule;
        api[name] = rule;
        return rule;
    }

    // exposeField is defineRule's counterpart for the cross-field rules,
    // whose signature is (rs, keyA, keyB) rather than variadic values.
    function exposeField(name, fn) {
        registry[name] = fn;
        GLOBAL[name] = fn;
        api[name] = fn;
        return fn;
    }

    // -----------------------------------------------------------------
    // Format validators
    // -----------------------------------------------------------------

    /** Not undefined/null, and not an empty string or array. @param {...*} values @returns {boolean} */
    var required = defineRule('required', 0, function (v) {
        if (v === undefined || v === null) return false;
        if (typeof v === 'string') return v.length > 0;
        if (isArray(v)) return v.length > 0;
        return true;
    });

    /**
     * Checks the value's type by name. Unlike a bare `typeof`, correctly
     * tells "array" and "null" apart from "object". Supported type names:
     * "string", "number", "boolean", "array", "object", "null",
     * "undefined", "function".
     * @param {string} typeName @param {...*} values @returns {boolean}
     */
    var type = defineRule('type', 1, function (typeName, v) {
        switch (typeName) {
            case 'string': return typeof v === 'string';
            case 'number': return typeof v === 'number';
            case 'boolean': return typeof v === 'boolean';
            case 'array': return isArray(v);
            case 'object': return v !== null && typeof v === 'object' && !isArray(v);
            case 'null': return v === null;
            case 'undefined': return v === undefined;
            case 'function': return typeof v === 'function';
            default: return false;
        }
    });

    /** A URL with a scheme (e.g. "https://example.com"). @param {...*} values @returns {boolean} */
    var url = defineRule('url', 0, function (v) {
        return typeof v === 'string' && /^[a-zA-Z][a-zA-Z0-9+.-]*:\/\/\S+$/.test(v);
    });

    /** A URL whose scheme is http or https. @param {...*} values @returns {boolean} */
    var httpUrl = defineRule('httpUrl', 0, function (v) {
        return typeof v === 'string' && /^https?:\/\/\S+$/i.test(v);
    });

    /** A syntactically valid email address. @param {...*} values @returns {boolean} */
    var email = defineRule('email', 0, function (v) {
        return typeof v === 'string' && /^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(v);
    });

    /** A UUID (any version). @param {...*} values @returns {boolean} */
    var uuid = defineRule('uuid', 0, function (v) {
        return typeof v === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(v);
    });

    /** An IPv4 address. @param {...*} values @returns {boolean} */
    var ipv4 = defineRule('ipv4', 0, function (v) {
        if (typeof v !== 'string') return false;
        var parts = v.split('.');
        if (parts.length !== 4) return false;
        for (var i = 0; i < 4; i++) {
            if (!/^\d{1,3}$/.test(parts[i])) return false;
            var n = parseInt(parts[i], 10);
            if (n < 0 || n > 255 || String(n) !== parts[i]) return false;
        }
        return true;
    });

    /** An IPv6 address (simplified format check). @param {...*} values @returns {boolean} */
    var ipv6 = defineRule('ipv6', 0, function (v) {
        if (typeof v !== 'string' || v.indexOf(':') === -1) return false;
        return v === '::' || /^([0-9a-fA-F]{0,4}:){2,7}[0-9a-fA-F]{0,4}$/.test(v);
    });

    /** An IPv4 or IPv6 address. @param {...*} values @returns {boolean} */
    var ip = defineRule('ip', 0, function (v) {
        return ipv4(v) === true || ipv6(v) === true;
    });

    /** A CIDR notation address (e.g. "10.0.0.0/8"). @param {...*} values @returns {boolean} */
    var cidr = defineRule('cidr', 0, function (v) {
        if (typeof v !== 'string') return false;
        var parts = v.split('/');
        if (parts.length !== 2 || !/^\d{1,3}$/.test(parts[1])) return false;
        var prefix = parseInt(parts[1], 10);
        if (ipv4(parts[0])) return prefix >= 0 && prefix <= 32;
        if (ipv6(parts[0])) return prefix >= 0 && prefix <= 128;
        return false;
    });

    /** A MAC address. @param {...*} values @returns {boolean} */
    var mac = defineRule('mac', 0, function (v) {
        return typeof v === 'string' && /^([0-9a-fA-F]{2}[:-]){5}[0-9a-fA-F]{2}$/.test(v);
    });

    /** Letters only. @param {...*} values @returns {boolean} */
    var alpha = defineRule('alpha', 0, function (v) {
        return typeof v === 'string' && /^[a-zA-Z]+$/.test(v);
    });

    /** Letters and digits only. @param {...*} values @returns {boolean} */
    var alphanumeric = defineRule('alphanumeric', 0, function (v) {
        return typeof v === 'string' && /^[a-zA-Z0-9]+$/.test(v);
    });

    /** A number, or a numeric string. @param {...*} values @returns {boolean} */
    var numeric = defineRule('numeric', 0, function (v) {
        if (typeof v === 'number') return !isNaN(v) && isFinite(v);
        return typeof v === 'string' && v.length > 0 && /^-?\d+(\.\d+)?$/.test(v);
    });

    /** ASCII characters only. @param {...*} values @returns {boolean} */
    var ascii = defineRule('ascii', 0, function (v) {
        return typeof v === 'string' && /^[\x00-\x7F]*$/.test(v);
    });

    /** A boolean, or the string "true"/"false". @param {...*} values @returns {boolean} */
    var boolean = defineRule('boolean', 0, function (v) {
        return typeof v === 'boolean' || v === 'true' || v === 'false';
    });

    /** A base64-encoded string. @param {...*} values @returns {boolean} */
    var base64 = defineRule('base64', 0, function (v) {
        return typeof v === 'string' && v.length > 0 && v.length % 4 === 0 && /^[A-Za-z0-9+/]*={0,2}$/.test(v);
    });

    /** A base64url-encoded string. @param {...*} values @returns {boolean} */
    var base64Url = defineRule('base64Url', 0, function (v) {
        return typeof v === 'string' && v.length > 0 && /^[A-Za-z0-9_-]+$/.test(v);
    });

    /** A hexadecimal string. @param {...*} values @returns {boolean} */
    var hex = defineRule('hex', 0, function (v) {
        return typeof v === 'string' && v.length > 0 && /^[0-9a-fA-F]+$/.test(v);
    });

    /** A #rgb or #rrggbb hex color. @param {...*} values @returns {boolean} */
    var hexcolor = defineRule('hexcolor', 0, function (v) {
        return typeof v === 'string' && /^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/.test(v);
    });

    /** An rgb(...) color string. @param {...*} values @returns {boolean} */
    var rgb = defineRule('rgb', 0, function (v) {
        return typeof v === 'string' && /^rgb\(\s*\d{1,3}\s*,\s*\d{1,3}\s*,\s*\d{1,3}\s*\)$/i.test(v);
    });

    /** An rgba(...) color string. @param {...*} values @returns {boolean} */
    var rgba = defineRule('rgba', 0, function (v) {
        return typeof v === 'string' && /^rgba\(\s*\d{1,3}\s*,\s*\d{1,3}\s*,\s*\d{1,3}\s*,\s*[\d.]+\s*\)$/i.test(v);
    });

    /** An hsl(...) color string. @param {...*} values @returns {boolean} */
    var hsl = defineRule('hsl', 0, function (v) {
        return typeof v === 'string' && /^hsl\(\s*\d{1,3}\s*,\s*\d{1,3}%\s*,\s*\d{1,3}%\s*\)$/i.test(v);
    });

    /** An hsla(...) color string. @param {...*} values @returns {boolean} */
    var hsla = defineRule('hsla', 0, function (v) {
        return typeof v === 'string' && /^hsla\(\s*\d{1,3}\s*,\s*\d{1,3}%\s*,\s*\d{1,3}%\s*,\s*[\d.]+\s*\)$/i.test(v);
    });

    /** A string that parses as valid JSON. @param {...*} values @returns {boolean} */
    var json = defineRule('json', 0, function (v) {
        if (typeof v !== 'string') return false;
        try {
            JSON.parse(v);
            return true;
        } catch (e) {
            return false;
        }
    });

    /** A JSON Web Token (format only, not signature-verified). @param {...*} values @returns {boolean} */
    var jwt = defineRule('jwt', 0, function (v) {
        if (typeof v !== 'string') return false;
        var parts = v.split('.');
        if (parts.length !== 3) return false;
        for (var i = 0; i < 3; i++) {
            if (!/^[A-Za-z0-9_-]+$/.test(parts[i])) return false;
        }
        return true;
    });

    /** A latitude between -90 and 90. @param {...*} values @returns {boolean} */
    var latitude = defineRule('latitude', 0, function (v) {
        var n = typeof v === 'number' ? v : parseFloat(v);
        return !isNaN(n) && n >= -90 && n <= 90;
    });

    /** A longitude between -180 and 180. @param {...*} values @returns {boolean} */
    var longitude = defineRule('longitude', 0, function (v) {
        var n = typeof v === 'number' ? v : parseFloat(v);
        return !isNaN(n) && n >= -180 && n <= 180;
    });

    /** A credit card number (Luhn checksum). @param {...*} values @returns {boolean} */
    var creditCard = defineRule('creditCard', 0, function (v) {
        if (typeof v !== 'string') return false;
        var stripped = v.replace(/[\s-]/g, '');
        if (!/^\d{12,19}$/.test(stripped)) return false;
        var sum = 0;
        var alt = false;
        for (var i = stripped.length - 1; i >= 0; i--) {
            var n = parseInt(stripped.charAt(i), 10);
            if (alt) {
                n *= 2;
                if (n > 9) n -= 9;
            }
            sum += n;
            alt = !alt;
        }
        return sum % 10 === 0;
    });

    function isIsbn10(v) {
        if (typeof v !== 'string') return false;
        var s = v.replace(/-/g, '');
        if (!/^\d{9}[\dX]$/.test(s)) return false;
        var sum = 0;
        for (var i = 0; i < 9; i++) sum += (i + 1) * parseInt(s.charAt(i), 10);
        var last = s.charAt(9) === 'X' ? 10 : parseInt(s.charAt(9), 10);
        sum += 10 * last;
        return sum % 11 === 0;
    }
    function isIsbn13(v) {
        if (typeof v !== 'string') return false;
        var s = v.replace(/-/g, '');
        if (!/^\d{13}$/.test(s)) return false;
        var sum = 0;
        for (var i = 0; i < 13; i++) {
            var n = parseInt(s.charAt(i), 10);
            sum += (i % 2 === 0) ? n : n * 3;
        }
        return sum % 10 === 0;
    }
    /** An ISBN-10 or ISBN-13, with a valid checksum. @param {...*} values @returns {boolean} */
    var isbn = defineRule('isbn', 0, function (v) {
        return isIsbn10(v) || isIsbn13(v);
    });

    /** A semantic version (semver.org). @param {...*} values @returns {boolean} */
    var semver = defineRule('semver', 0, function (v) {
        return typeof v === 'string' && /^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$/.test(v);
    });

    /** A ULID. @param {...*} values @returns {boolean} */
    var ulid = defineRule('ulid', 0, function (v) {
        return typeof v === 'string' && /^[0-7][0-9A-HJKMNP-TV-Z]{25}$/.test(v);
    });

    /** A MongoDB ObjectId (24 hex characters). @param {...*} values @returns {boolean} */
    var mongoId = defineRule('mongoId', 0, function (v) {
        return typeof v === 'string' && /^[0-9a-fA-F]{24}$/.test(v);
    });

    /** An ISO8601-ish date or datetime string. @param {...*} values @returns {boolean} */
    var datetime = defineRule('datetime', 0, function (v) {
        if (typeof v !== 'string') return false;
        if (!/^\d{4}-\d{2}-\d{2}([T ]\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:?\d{2})?)?$/.test(v)) return false;
        return !isNaN(Date.parse(v));
    });

    /** A valid hostname label sequence. @param {...*} values @returns {boolean} */
    var hostname = defineRule('hostname', 0, function (v) {
        if (typeof v !== 'string' || v.length === 0 || v.length > 253) return false;
        return /^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$/.test(v);
    });

    /** A fully-qualified domain name (a hostname with at least one dot). @param {...*} values @returns {boolean} */
    var fqdn = defineRule('fqdn', 0, function (v) {
        return hostname(v) === true && typeof v === 'string' && v.indexOf('.') !== -1;
    });

    /** An E.164 phone number (e.g. "+14155552671"). @param {...*} values @returns {boolean} */
    var e164 = defineRule('e164', 0, function (v) {
        return typeof v === 'string' && /^\+[1-9]\d{1,14}$/.test(v);
    });

    /** An ISO 3166-1 alpha-2/alpha-3 country code (format only). @param {...*} values @returns {boolean} */
    var countryCode = defineRule('countryCode', 0, function (v) {
        return typeof v === 'string' && /^[A-Z]{2,3}$/.test(v);
    });

    /** An ISO 4217 currency code (format only). @param {...*} values @returns {boolean} */
    var currencyCode = defineRule('currencyCode', 0, function (v) {
        return typeof v === 'string' && /^[A-Z]{3}$/.test(v);
    });

    /** Contains an HTML tag. @param {...*} values @returns {boolean} */
    var html = defineRule('html', 0, function (v) {
        return typeof v === 'string' && /<[a-zA-Z][^>]*>/.test(v);
    });

    // -----------------------------------------------------------------
    // Comparison / string-op validators (parametrized: param comes first)
    // -----------------------------------------------------------------

    /** Numeric >= n, or string/array length >= n. @param {number} n @param {...*} values @returns {boolean} */
    var min = defineRule('min', 1, function (n, v) {
        if (typeof v === 'number') return v >= n;
        if (typeof v === 'string' || isArray(v)) return v.length >= n;
        return false;
    });

    /** Numeric <= n, or string/array length <= n. @param {number} n @param {...*} values @returns {boolean} */
    var max = defineRule('max', 1, function (n, v) {
        if (typeof v === 'number') return v <= n;
        if (typeof v === 'string' || isArray(v)) return v.length <= n;
        return false;
    });

    /** String/array length exactly n. @param {number} n @param {...*} values @returns {boolean} */
    var len = defineRule('len', 1, function (n, v) {
        return (typeof v === 'string' || isArray(v)) && v.length === n;
    });

    /**
     * Checks that every element in the array is unique. Primitives are
     * compared by type+value; objects/arrays are compared structurally
     * (via JSON.stringify, so key order matters for object elements).
     * @param {...Array} values @returns {boolean}
     */
    var distinct = defineRule('distinct', 0, function (v) {
        if (!isArray(v)) return false;
        var seen = {};
        for (var i = 0; i < v.length; i++) {
            var el = v[i];
            var key = (typeof el === 'object' && el !== null) ? JSON.stringify(el) : (typeof el) + ':' + String(el);
            if (Object.prototype.hasOwnProperty.call(seen, key)) return false;
            seen[key] = true;
        }
        return true;
    });

    /** Value is one of the given list. @param {Array} list @param {...*} values @returns {boolean} */
    var oneOf = defineRule('oneOf', 1, function (list, v) {
        if (!isArray(list)) return false;
        for (var i = 0; i < list.length; i++) {
            if (list[i] === v) return true;
        }
        return false;
    });

    /** String contains the given substring. @param {string} substr @param {...*} values @returns {boolean} */
    var contains = defineRule('contains', 1, function (substr, v) {
        return typeof v === 'string' && v.indexOf(substr) !== -1;
    });

    /** String contains any of the given characters. @param {string} chars @param {...*} values @returns {boolean} */
    var containsAny = defineRule('containsAny', 1, function (chars, v) {
        if (typeof v !== 'string' || typeof chars !== 'string') return false;
        for (var i = 0; i < chars.length; i++) {
            if (v.indexOf(chars.charAt(i)) !== -1) return true;
        }
        return false;
    });

    /** String does not contain the given substring. @param {string} substr @param {...*} values @returns {boolean} */
    var excludes = defineRule('excludes', 1, function (substr, v) {
        return typeof v === 'string' && v.indexOf(substr) === -1;
    });

    /** String starts with the given prefix. @param {string} prefix @param {...*} values @returns {boolean} */
    var startsWith = defineRule('startsWith', 1, function (prefix, v) {
        return typeof v === 'string' && v.indexOf(prefix) === 0;
    });

    /** String ends with the given suffix. @param {string} suffix @param {...*} values @returns {boolean} */
    var endsWith = defineRule('endsWith', 1, function (suffix, v) {
        if (typeof v !== 'string' || typeof suffix !== 'string') return false;
        return v.indexOf(suffix, v.length - suffix.length) !== -1;
    });

    /** Entirely lowercase (and has at least one letter). @param {...*} values @returns {boolean} */
    var lowercase = defineRule('lowercase', 0, function (v) {
        return typeof v === 'string' && v === v.toLowerCase() && v !== v.toUpperCase();
    });

    /** Entirely uppercase (and has at least one letter). @param {...*} values @returns {boolean} */
    var uppercase = defineRule('uppercase', 0, function (v) {
        return typeof v === 'string' && v === v.toUpperCase() && v !== v.toLowerCase();
    });

    /** Strictly equal (===) to other. @param {*} other @param {...*} values @returns {boolean} */
    var eq = defineRule('eq', 1, function (other, v) { return v === other; });

    /** Not strictly equal (!==) to other. @param {*} other @param {...*} values @returns {boolean} */
    var ne = defineRule('ne', 1, function (other, v) { return v !== other; });

    /** Greater than other. @param {*} other @param {...*} values @returns {boolean} */
    var gt = defineRule('gt', 1, function (other, v) { return v > other; });

    /** Greater than or equal to other. @param {*} other @param {...*} values @returns {boolean} */
    var gte = defineRule('gte', 1, function (other, v) { return v >= other; });

    /** Less than other. @param {*} other @param {...*} values @returns {boolean} */
    var lt = defineRule('lt', 1, function (other, v) { return v < other; });

    /** Less than or equal to other. @param {*} other @param {...*} values @returns {boolean} */
    var lte = defineRule('lte', 1, function (other, v) { return v <= other; });

    // -----------------------------------------------------------------
    // Cross-field validators — compare two named keys on an object,
    // since a value-only signature can't express "these two fields".
    // -----------------------------------------------------------------

    function fieldCompare(name, cmp) {
        return exposeField(name, function (obj, keyA, keyB) {
            var a = obj ? obj[keyA] : undefined;
            var b = obj ? obj[keyB] : undefined;
            var ok = !!cmp(a, b);
            if (!ok) record('error', name + ': ' + keyA + ' vs ' + keyB + ' failed comparison', keyA);
            return ok;
        });
    }

    /** rs[keyA] === rs[keyB]. @param {object} obj @param {string} keyA @param {string} keyB @returns {boolean} */
    var eqField = fieldCompare('eqField', function (a, b) { return a === b; });
    /** rs[keyA] !== rs[keyB]. @param {object} obj @param {string} keyA @param {string} keyB @returns {boolean} */
    var neField = fieldCompare('neField', function (a, b) { return a !== b; });
    /** rs[keyA] > rs[keyB]. @param {object} obj @param {string} keyA @param {string} keyB @returns {boolean} */
    var gtField = fieldCompare('gtField', function (a, b) { return a > b; });
    /** rs[keyA] >= rs[keyB]. @param {object} obj @param {string} keyA @param {string} keyB @returns {boolean} */
    var gteField = fieldCompare('gteField', function (a, b) { return a >= b; });
    /** rs[keyA] < rs[keyB]. @param {object} obj @param {string} keyA @param {string} keyB @returns {boolean} */
    var ltField = fieldCompare('ltField', function (a, b) { return a < b; });
    /** rs[keyA] <= rs[keyB]. @param {object} obj @param {string} keyA @param {string} keyB @returns {boolean} */
    var lteField = fieldCompare('lteField', function (a, b) { return a <= b; });

    // -----------------------------------------------------------------
    // Meta API
    // -----------------------------------------------------------------

    /**
     * Records a blocking failure with a custom message if condition is
     * falsy — the escape hatch for one-off custom checks that don't need a
     * reusable named rule. A failing assert() blocks the deployment; for a
     * non-blocking check, use warn() instead.
     * @param {*} condition @param {string} message @returns {boolean}
     */
    function assert(condition, message) {
        if (!condition) record('error', message);
        return !!condition;
    }

    /**
     * Records a non-blocking warning with a custom message if condition is
     * falsy. Same shape as assert(), but a script that only produces
     * warnings still passes — use this for anomalies worth flagging without
     * rejecting the deployment (e.g. "replica count unusually high").
     * @param {*} condition @param {string} message @returns {boolean}
     */
    function warn(condition, message) {
        if (!condition) record('warning', message);
        return !!condition;
    }

    /**
     * Registers a new named, reusable validator — usable immediately
     * afterward exactly like a built-in (as a bare global and gatekeep.name).
     * @param {string} name @param {function(*): boolean} fn @returns {function}
     */
    function extend(name, fn) {
        return defineRule(name, 0, fn);
    }

    /**
     * Returns every failure/warning recorded so far in this script run, as
     * {severity, message, field} objects. severity is "error" (blocking) or
     * "warning" (non-blocking); field is only present for rule.on(...) and
     * cross-field-rule failures, omitted otherwise.
     * @returns {Array<{severity: string, message: string, field: (string|undefined)}>}
     */
    function results() {
        return records.slice();
    }

    api.assert = assert;
    api.warn = warn;
    api.extend = extend;
    api.results = results;
    api.rules = registry;

    return api;
})();
