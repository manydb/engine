// Mongo-shell shim evaluated by goja after values.js. Natives: __op, __run, __oid, __print, __db.
// Values cross into Go as extended JSON, so BSON-only types are plain {"$..."} objects.
(function (g) {
  // captured before user code runs, so reassigning the globals cannot redirect the shim
  var ser = g.__ser, opN = __op, runN = __run, printN = __print;
  function hasOwn(o, p) { return Object.prototype.hasOwnProperty.call(o, p); }

  function call(dbn, coll, op, args) {
    var r = JSON.parse(opN(dbn, coll, op, ser({ a: args }, 0, true)));
    var v = r.v;
    if (r.m && v !== null && typeof v === "object") Object.defineProperty(v, "__msg", { value: r.m });
    return v;
  }
  g.__call = call;

  function args(a) { return Array.prototype.slice.call(a); }
  // String(undefined) would name a collection "undefined"
  function named(n, what) {
    if (typeof n !== "string" || n === "") throw new Error(what + ": argument 1 must be a name");
    return n;
  }
  // a limit that cannot be read must not become "no limit"
  function whole(n, what) {
    var v = n !== null && typeof n === "object" ? Number(n.$numberInt || n.$numberLong) : n;
    if (typeof v !== "number" || Math.floor(v) !== v || !isFinite(v)) throw new Error(what + " needs a whole number");
    return v;
  }

  function Cursor(s) {
    var buf = null, i = 0, self = this;
    Object.defineProperty(this, "_s", { value: s });
    function all() { if (!buf) buf = JSON.parse(runN(ser(s, 0, true))).v; return buf; }
    var m = {
      sort: function (x) { s.sort = x; return self; },
      limit: function (n) { s.limit = whole(n, "limit"); return self; },
      skip: function (n) { s.skip = whole(n, "skip"); return self; },
      project: function (p) { s.proj = p; return self; },
      projection: function (p) { s.proj = p; return self; },
      pretty: function () { return self; },
      toArray: all,
      forEach: function (f) { all().forEach(f); },
      map: function (f) { return all().map(f); },
      hasNext: function () { return i < all().length; },
      next: function () { return all()[i++]; },
      itcount: function () { return all().length; },
      count: function () {
        if (s.kind !== "find") return all().length;
        var o = {};
        Object.keys(s.opts).forEach(function (k) { if (!hasOwn(noCount, k)) o[k] = s.opts[k]; });
        if (s.limit) o.limit = Math.abs(s.limit);
        if (s.skip) o.skip = s.skip;
        return call(s.db, s.coll, "countDocuments", [s.a[0], o]);
      }
    };
    Object.keys(m).forEach(function (k) { Object.defineProperty(self, k, { value: m[k] }); });
  }

  // find options that do not change how many documents there are
  var noCount = { allowDiskUse: 1, batchSize: 1, noCursorTimeout: 1, returnKey: 1, showRecordId: 1 };
  var ops = ["estimatedDocumentCount", "distinct", "insertOne", "insertMany", "updateOne",
    "updateMany", "replaceOne", "deleteOne", "deleteMany", "remove", "createIndex", "dropIndex", "getIndexes", "drop", "renameCollection"];

  function mkColl(dbn, name) {
    var m = {
      getName: function () { return name; },
      find: function (f, p, o) {
        if (arguments.length > 3) throw new Error("find takes at most 3 arguments");
        if (o === undefined || o === null) o = {};
        if (typeof o !== "object" || Array.isArray(o)) throw new Error("find: argument 3 must be a document");
        var s = { db: dbn, coll: name, kind: "find", a: [f === undefined ? {} : f], proj: p, opts: {}, limit: 0, skip: 0 }, c = new Cursor(s);
        Object.keys(o).forEach(function (k) {
          if (o[k] === undefined || o[k] === null) return;
          if (k === "sort" || k === "limit" || k === "skip") c[k](o[k]);
          else if (k !== "projection") s.opts[k] = o[k];
          else if (p === undefined || p === null) s.proj = o[k];
        });
        return c;
      },
      aggregate: function (p, o) {
        if (p === undefined) p = [];
        if (!Array.isArray(p)) { p = args(arguments); o = undefined; } // aggregate(stage, stage)
        else if (arguments.length > 2) throw new Error("aggregate takes at most 2 arguments");
        return new Cursor({ db: dbn, coll: name, kind: "aggregate", a: [p], opts: o, limit: 0, skip: 0 });
      }
    };
    // Only the reads may go without a filter: Go refuses a missing one.
    ["findOne", "countDocuments"].forEach(function (op) {
      m[op] = function () {
        var a = args(arguments);
        if (a[0] === undefined) a[0] = {};
        return call(dbn, name, op, a);
      };
    });
    ops.forEach(function (op) {
      m[op] = function () { return call(dbn, name, op, args(arguments)); };
    });
    m.count = m.countDocuments;
    m.insert = function (d) { return m[Array.isArray(d) ? "insertMany" : "insertOne"].apply(null, arguments); };
    return callable(m, name, function (p) { return mkColl(dbn, name + "." + p); });
  }

  // A name that is no method is a collection (db.a.b). Calling it is a method this shell does not have.
  function callable(m, name, coll) {
    return new Proxy(function () {}, {
      get: function (_, p) {
        if (typeof p !== "string") return undefined;
        return hasOwn(m, p) ? m[p] : coll(p);
      },
      apply: function () {
        throw new Error("the method " + name.slice(name.lastIndexOf(".") + 1) + "() is not available here: send the server's own command with db.runCommand({...})");
      }
    });
  }

  function mkDB(dbn) {
    var m = {
      getName: function () { return dbn; },
      getCollection: function (n) { return mkColl(dbn, named(n, "getCollection")); },
      getSiblingDB: function (n) { return mkDB(named(n, "getSiblingDB")); },
      getCollectionNames: function () { return call(dbn, "", "listCollectionNames", args(arguments)); },
      createCollection: function (n) { return call(dbn, named(n, "createCollection"), "createCollection", args(arguments).slice(1)); },
      createView: function (n) { return call(dbn, named(n, "createView"), "createView", args(arguments).slice(1)); },
      dropDatabase: function () { return call(dbn, "", "dropDatabase", args(arguments)); },
      runCommand: function () { return call(dbn, "", "runCommand", args(arguments)); },
      adminCommand: function () { return call("admin", "", "runCommand", args(arguments)); }
    };
    return callable(m, dbn, function (p) { return mkColl(dbn, p); });
  }
  g.db = mkDB(__db);

  g.print = function () {
    printN(Array.prototype.map.call(arguments, function (x) { return typeof x === "string" || typeof x === "number" ? String(x) : ser(x); }).join(" "));
  };
  g.printjson = function (x) { printN(ser(x, 2)); };
  g.__named = function (arr, col) { return arr.map(function (x) { var o = {}; o[col] = x; return o; }); };

  g.__finish = function (v) {
    if (v === undefined) return '{"k":"u"}';
    if (v instanceof Cursor) return ser({ k: "c", s: v._s }, 0, true);
    return ser({ k: "v", v: v, m: v !== null && typeof v === "object" ? v.__msg : undefined });
  };
})(this);
