// BSON value helpers, shared by the shell (shim.js) and the restricted raw-filter runtime, which
// gets nothing else: no db, no natives but the makers of new ids. __ser renders a value as extended JSON. JSON itself writes NaN and Infinity as null
// and leaves out undefined and functions, and a filter without its field matches every document. So for the server (send)
// undefined is null, as in mongosh, and a value that has no form is an error.
(function (g) {
  g.__ser = function (v, ind, send) {
    return JSON.stringify(v, function (k, x) {
      var raw = this[k];
      if (raw instanceof Number) raw = raw.valueOf();
      if (typeof raw === "number" && (raw !== raw || raw === 1 / 0 || raw === -1 / 0)) return { "$numberDouble": String(raw) };
      if (raw === 0 && 1 / raw < 0) return { "$numberDouble": "-0.0" };
      if (send) {
        if (raw === undefined) return null;
        var kind = typeof raw === "function" || typeof raw === "symbol" ? typeof raw : Object.prototype.toString.call(raw).slice(8, -1);
        if (/^(function|symbol|Map|Set|WeakMap|WeakSet|Promise)$/.test(kind)) throw new TypeError("a " + kind + " cannot be sent to the server" + (k ? " (" + k + ")" : ""));
        if (raw instanceof Date && isNaN(raw.getTime())) throw new TypeError("invalid date" + (k ? " (" + k + ")" : ""));
      }
      if (raw instanceof Date) return isNaN(raw.getTime()) ? null : { "$date": raw.toISOString() };
      if (raw instanceof RegExp) return { "$regularExpression": { pattern: raw.source, options: raw.flags.replace(/[^imsx]/g, "") } };
      return x;
    }, ind);
  };

  g.ObjectId = function (h) { return { "$oid": h === undefined ? __oid() : String(h) }; };
  g.ISODate = function (s) { return s === undefined ? new Date() : new Date(s); };
  g.NumberLong = function (n) { return { "$numberLong": String(n) }; };
  g.NumberInt = function (n) { return { "$numberInt": String(Math.trunc(Number(n))) }; };
  g.NumberDecimal = function (s) { return { "$numberDecimal": String(s) }; };
  // the names mongosh uses today
  g.Long = g.NumberLong;
  g.Int32 = g.NumberInt;
  g.Double = function (n) { n = Number(n); return { "$numberDouble": n === 0 && 1 / n < 0 ? "-0.0" : String(n) }; };
  g.Decimal128 = g.NumberDecimal;
  g.UUID = function (s) { return { "$uuid": s === undefined ? __uuid() : String(s) }; };
  g.BinData = function (t, b) { return { "$binary": { base64: String(b), subType: ("0" + Number(t).toString(16)).slice(-2) } }; };
  g.Timestamp = function (t, i) { return { "$timestamp": { t: Number(t), i: Number(i) } }; };
  g.MinKey = function () { return { "$minKey": 1 }; };
  g.MaxKey = function () { return { "$maxKey": 1 }; };
})(this);
