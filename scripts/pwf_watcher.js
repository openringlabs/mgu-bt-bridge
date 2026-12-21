"use strict";

// Node 8 compatible SOME/IP watcher for BMW VehicleCondition (PWF) and
// SteeringWheelPushButton (optional + FrontCCU debug).
// Emits single-line updates on stdout:
//   READY <configSource> <hasGetter>
//   AVAIL <0|1>
//   PWF <numericState> <stateName>
//   BTN_READY <configSource>
//   BTN_AVAIL <0|1>
//   BTN TEL DOWN|UP
//   SNAP_READY <configSource>
//   SNAP_ERR <message>
//   SNAPBACK <message>
//   BC_READY <configSource>
//   BC_WIDGET <seq> <value>
//   BC_ERR <message>
//   BTNDBG <field> <json>
//   BTN_ERR <message>
//   ERR <message>
// Note: someip.node hangs in C++ atexit destructors on normal exit, breaks
// process.stdin callbacks, and deadlocks on concurrent buildProxy/init calls.
// All SOME/IP calls are serialized on fresh setImmediate ticks; stopped via SIGKILL.

const fs = require("fs");
const path = require("path");
const someip = require("/usr/lib/someip.node");

const VC_IFACE = "de.bmw.infrastructure.VehicleCondition";
const VC_FIELD = "VehicleCondition";
const KEY_IFACE = "de.bmw.infotainment.vehicle.Vehicle2";
const KEY_FIELD = "statusKeySearch";
const SWPB_IFACE = "de.bmw.infotainment.controlelements.SteeringWheelPushButton";
const FCCU_IFACE = "de.bmw.infotainment.controlelements.FrontCCU";
const HMI_CTX_IFACE = "de.bmw.infotainment.hmi.hmicontext.HMIContext";
const HMI_CTX_INSTANCE = "HMI_CID";
const BC_STATE_PATH = "/dev/shm/mgu-bc-state.json";
const AAP_MGR_IFACE = "de.bmw.infotainment.sdi.aap.androidautoprojectedmanager.AndroidAutoProjectedManager";
const AAP_MGR_INSTANCE = "AndroidAutoProjectedManagerInst1";
const AA_VISIBLE_CONTEXT = 21844;
const POPUP_VISIBLE_CONTEXT = 20660;
const CATALOG_PATH = "/etc/oap/someip/someip-interfaces.json";
const APPMGMT_PATH = "/usr/lib/oap-mainapp/src/AppManagement/AppManagement.js";

const KEY_STATES = {
  SCHLUESSEL_IM_INNENRAUM_NICHT_GEFUNDEN: 0,
  SCHLUESSELANWESENHEIT_UNBEKANNT: 1,
  SCHLUESSEL_NACH_LOGIK_SEHR_WAHRSCHEINLICH_IM_INNENRAUM: 2,
  SCHLUESSEL_NACH_LOGIK_SICHER_IM_INNENRAUM: 3,
  SCHLUESSEL_IM_INNENRAUM_GEFUNDEN: 4,
  FUNKTIONSSCHNITTSTELLE_IST_NICHT_VERFUEGBAR: 13,
  FUNKTION_MELDET_FEHLER: 14,
  SIGNAL_UNBEFUELLT: 15,
};
const KEY_NAMES = {};
Object.keys(KEY_STATES).forEach((k) => {
  KEY_NAMES[KEY_STATES[k]] = k;
});

const CONDITIONS = {
  PARKEN_BN_NIO: 1,
  PARKEN_BN_IO: 2,
  STANDFUNKTIONEN_KUNDE_NICHT_IM_FZG: 3,
  WOHNEN: 5,
  PRUEFEN_ANALYSE_DIAGNOSE: 7,
  FAHRBEREITSCHAFT_HERSTELLEN: 8,
  FAHREN: 10,
  FAHRBEREITSCHAFT_BEENDEN: 12,
};

const NAMES = {};
Object.keys(CONDITIONS).forEach((k) => {
  NAMES[CONDITIONS[k]] = k;
});

function parseArgs(argv) {
  const out = {
    pwf: true,
    config: "",
    pollMs: 3000,
    key: false,
    btn: false,
    swpbConfig: "",
    fccuConfig: "",
    btnDebug: false,
    telSnapback: false,
    bc: null,
  };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === "--pwf" && i + 1 < argv.length) {
      out.pwf = argv[++i] !== "0";
    } else if (a === "--config" && i + 1 < argv.length) {
      out.config = argv[++i];
    } else if (a === "--poll" && i + 1 < argv.length) {
      const v = parseInt(argv[++i], 10);
      if (!isNaN(v) && v >= 0) out.pollMs = v;
    } else if (a === "--key" && i + 1 < argv.length) {
      out.key = argv[++i] !== "0";
    } else if (a === "--btn" && i + 1 < argv.length) {
      out.btn = argv[++i] !== "0";
    } else if (a === "--swpb-config" && i + 1 < argv.length) {
      out.swpbConfig = argv[++i];
    } else if (a === "--fccu-config" && i + 1 < argv.length) {
      out.fccuConfig = argv[++i];
    } else if (a === "--btn-debug" && i + 1 < argv.length) {
      out.btnDebug = argv[++i] !== "0";
    } else if (a === "--tel-snapback" && i + 1 < argv.length) {
      out.telSnapback = argv[++i] !== "0";
    } else if (a === "--bc" && i + 1 < argv.length) {
      out.bc = argv[++i] !== "0";
    }
  }
  if (out.bc === null) {
    out.bc = out.btn;
  }
  return out;
}

let cachedCatalogDb = null;
let cachedIfGen = null;

function getCatalogDeps() {
  if (!cachedCatalogDb) {
    if (!fs.existsSync(CATALOG_PATH)) {
      throw new Error("missing " + CATALOG_PATH);
    }
    cachedCatalogDb = JSON.parse(fs.readFileSync(CATALOG_PATH, "utf8"));
  }
  if (!cachedIfGen) {
    if (!fs.existsSync(APPMGMT_PATH)) {
      throw new Error("missing " + APPMGMT_PATH);
    }
    const bundleText = fs.readFileSync(APPMGMT_PATH, "utf8");
    const m = /"someip-interfaces-generator\/IFConfigGenerator(?:\.js)?":(\d+)/.exec(bundleText);
    const tail = /,\{\},\[\d+\]\)\s*;?\s*$/;
    if (!m || !tail.test(bundleText)) {
      throw new Error("IFConfigGenerator not found in " + APPMGMT_PATH);
    }
    const bundleReq = new Function("require", "return " + bundleText.replace(tail, ",{},[])"))(require);
    cachedIfGen = bundleReq(m[1]);
  }
  return { db: cachedCatalogDb, ifGen: cachedIfGen };
}

function generateFromCatalog(iface, attrMap, methodList, instanceName) {
  const { db, ifGen } = getCatalogDeps();
  const ifaceDef = db && db.interfaces && db.interfaces[iface];
  if (!ifaceDef) {
    throw new Error(iface + " not present in " + CATALOG_PATH);
  }

  const attrs = {};
  if (attrMap) {
    Object.keys(attrMap).forEach((field) => {
      const fieldDef = ifaceDef.fields && ifaceDef.fields[field];
      if (!fieldDef) return;
      const access = (fieldDef.getter && fieldDef.getter.id ? "r" : "") + (fieldDef.notifier ? "s" : "");
      if (access) attrs[field] = access;
    });
  }
  const methods = Array.isArray(methodList) ? methodList.filter((m) => ifaceDef.methods && ifaceDef.methods[m]) : [];
  if (Object.keys(attrs).length === 0 && methods.length === 0) {
    throw new Error("no matching fields/methods in " + iface);
  }

  const manifest = { proxies: {}, services: {} };
  const proxySpec = { instances: [instanceName || "1"] };
  if (Object.keys(attrs).length > 0) proxySpec.attributes = attrs;
  if (methods.length > 0) proxySpec.methods = methods;
  manifest.proxies[iface] = proxySpec;

  const generated = ifGen.generate(db, manifest);
  if (!generated || !generated[iface]) {
    throw new Error("IFConfigGenerator returned no config for " + iface);
  }
  return { cfg: generated[iface], source: "catalog" };
}

function findPrebuiltPaths(iface, preferred) {
  const fileName = iface.replace(/\./g, "_") + ".json";
  const candidates = [];
  if (preferred) candidates.push(preferred);
  try {
    const oapRoot = "/var/opt/public/oap";
    if (fs.existsSync(oapRoot)) {
      fs.readdirSync(oapRoot).forEach((entry) => {
        if (entry.indexOf("oap_") === 0) {
          candidates.push(path.join(oapRoot, entry, "someipInterfaces", fileName));
        }
      });
    }
  } catch (e) {
    // ignore unreadable directories when running with dropped UID
  }
  candidates.push(path.join("/usr/lib/oap-mainapp/src-gen", fileName));
  return candidates;
}

function loadConfig(iface, requiredField, preferredPath, catalogAttrs) {
  const candidates = findPrebuiltPaths(iface, preferredPath);
  for (let i = 0; i < candidates.length; i++) {
    const p = candidates[i];
    try {
      if (fs.existsSync(p)) {
        const cfg = JSON.parse(fs.readFileSync(p, "utf8"));
        if (cfg && cfg.fields && cfg.fields[requiredField]) {
          return { cfg, source: p };
        }
      }
    } catch (e) {
      // try next candidate
    }
  }
  return generateFromCatalog(iface, catalogAttrs);
}

function emit(line) {
  process.stdout.write(line + "\n");
}

let someipQueue = Promise.resolve();
function nextTick(fn) {
  const p = someipQueue.then(
    () =>
      new Promise((resolve, reject) => {
        setImmediate(() => {
          let r;
          try {
            r = Promise.resolve(fn());
          } catch (e) {
            r = Promise.reject(e);
          }
          r.then(resolve, reject);
        });
      })
  );
  someipQueue = p.catch(() => {});
  return p;
}

function parseCondition(val) {
  if (!val || typeof val !== "object") return null;
  const raw = val.statusConditionVehicle !== undefined ? val.statusConditionVehicle : val.value;
  if (raw === undefined || raw === null) return null;
  const n = typeof raw === "number" ? raw : CONDITIONS[String(raw)];
  if (!(n >= 1 && n <= 12)) return null;
  return { num: n, name: NAMES[n] || String(raw) };
}

function startPWF(args) {
  let loaded;
  try {
    loaded = loadConfig(VC_IFACE, VC_FIELD, args.config, { VehicleCondition: "rs" });
  } catch (err) {
    emit("ERR config: " + (err && err.message ? err.message : String(err)));
    return Promise.resolve();
  }

  const cfg = loaded.cfg;
  const fieldCfg = cfg.fields && cfg.fields[VC_FIELD];
  const hasGetter = !!(fieldCfg && fieldCfg.getter);
  const hasEvent = !!(fieldCfg && (fieldCfg.event || fieldCfg.notifier));

  let lastNum = -1;
  let available = false;
  let proxy = null;

  function onSample(v) {
    const c = parseCondition(v);
    if (!c) return;
    if (c.num !== lastNum) {
      lastNum = c.num;
      emit("PWF " + c.num + " " + c.name);
    }
  }

  function fetchOnce() {
    if (!proxy || !hasGetter) return;
    try {
      proxy.getValue(VC_FIELD, 3000).then(onSample).catch(() => {});
    } catch (e) {
      // ignore transient getValue errors
    }
  }

  return nextTick(() => someip.buildProxy(cfg, "1").then((px) => px.init().then(() => px)))
    .then((px) => {
      proxy = px;
      return nextTick(() => {
        try {
          return px.subscribeToAvailability((a) => {
            const next = !!a;
            if (next !== available) {
              available = next;
              emit("AVAIL " + (next ? "1" : "0"));
            }
            if (next) {
              setImmediate(fetchOnce);
            }
          });
        } catch (e) {
          return null;
        }
      })
        .then(() => {
          if (!hasEvent) return null;
          return nextTick(() => px.subscribe({ name: VC_FIELD, onReceive: onSample }));
        })
        .then(() => px);
    })
    .then((px) => {
      emit("READY " + loaded.source + " getter=" + (hasGetter ? "1" : "0"));
      try {
        if (px.isAvailable && px.isAvailable()) {
          if (!available) {
            available = true;
            emit("AVAIL 1");
          }
          setImmediate(fetchOnce);
        }
      } catch (e) {
        // ignore
      }
      if (hasGetter && args.pollMs > 0) {
        setInterval(() => {
          if (available) {
            setImmediate(fetchOnce);
          }
        }, args.pollMs);
      }
    })
    .catch((err) => {
      emit("ERR " + (err && err.message ? err.message : String(err)));
    });
}

function createSnapbackController() {
  let aapPx = null;
  let aapAvail = false;
  let aapStream = false;
  let lastCtx = -1;
  let lastAAExitMs = 0;

  let armed = false;
  let sawPopup = false;
  let snapTimer = null;
  let fallbackTimer = null;

  function clearTimers() {
    if (snapTimer) {
      clearTimeout(snapTimer);
      snapTimer = null;
    }
    if (fallbackTimer) {
      clearTimeout(fallbackTimer);
      fallbackTimer = null;
    }
  }

  function disarm() {
    armed = false;
    sawPopup = false;
    clearTimers();
  }

  function isAAInFocus() {
    return aapStream || lastCtx === AA_VISIBLE_CONTEXT;
  }

  function fireSnapback(reason) {
    if (!armed || !aapPx || !aapAvail) {
      disarm();
      return;
    }
    const ctx = lastCtx;
    disarm();
    emit("SNAPBACK TEL popup (" + reason + ", ctx=" + ctx + ") -> requestProjectedUi(MAPS)");
    setImmediate(() => {
      aapPx.callMethod("requestProjectedUi", { screen: "MAPS" }).catch((err) => {
        emit("SNAP_ERR requestProjectedUi: " + (err && err.message ? err.message : String(err)));
      });
    });
  }

  function evaluate() {
    if (!armed) return;
    if (lastCtx !== AA_VISIBLE_CONTEXT && lastCtx >= 0) {
      sawPopup = true;
    }
    if (sawPopup && aapStream && lastCtx === AA_VISIBLE_CONTEXT) {
      disarm();
      return;
    }
    if (lastCtx === POPUP_VISIBLE_CONTEXT && !aapStream && !snapTimer) {
      // Wait briefly so aapd finishes its NATIVE focus transition before reclaiming UI.
      snapTimer = setTimeout(() => {
        snapTimer = null;
        fireSnapback("popup+stream_off");
      }, 150);
    }
  }

  return {
    attachAAP(px) {
      aapPx = px;
    },
    setAAPAvail(avail) {
      aapAvail = !!avail;
    },
    onStream(streaming) {
      const next = !!streaming;
      if (aapStream && !next) {
        lastAAExitMs = Date.now();
      }
      aapStream = next;
      evaluate();
    },
    onGraphicalContext(ctxVal) {
      if (!ctxVal || typeof ctxVal.visibleContext !== "number") return;
      const next = ctxVal.visibleContext;
      if (lastCtx === AA_VISIBLE_CONTEXT && next !== AA_VISIBLE_CONTEXT) {
        lastAAExitMs = Date.now();
      }
      lastCtx = next;
      evaluate();
    },
    onTelDown() {
      const recentlyInAA = Date.now() - lastAAExitMs <= 1500;
      if ((!isAAInFocus() && !recentlyInAA) || !aapPx || !aapAvail) {
        return;
      }
      clearTimers();
      armed = true;
      sawPopup = lastCtx !== AA_VISIBLE_CONTEXT && lastCtx >= 0;
      fallbackTimer = setTimeout(() => {
        fallbackTimer = null;
        if (armed && lastCtx !== AA_VISIBLE_CONTEXT) {
          fireSnapback("fallback_timeout");
        } else {
          disarm();
        }
      }, 1100);
      evaluate();
    },
  };
}

function startButtons(args, snapCtrl) {
  let loaded;
  try {
    loaded = loadConfig(SWPB_IFACE, "statusTelephoneButton", args.swpbConfig, {
      statusTelephoneButton: "rs",
      statusPTTButton1: "rs",
      statusSpecialFunctionButton: "rs",
      statusSpecialFunctionButton2: "rs",
      operationSteerWheelFAV: "rs",
      operationSteerWheelFC: "rs",
    });
  } catch (err) {
    emit("BTN_ERR config: " + (err && err.message ? err.message : String(err)));
    return Promise.resolve();
  }

  const cfg = loaded.cfg;
  let btnAvail = false;
  let lastTel = "";

  function onTel(v) {
    if (!v || typeof v !== "object") return;
    const raw = v.operationPushButtonTelephoneSteeringWheel;
    if (raw === 1 || raw === "TASTER_TEL_GEDRUECKT") {
      if (lastTel !== "DOWN") {
        lastTel = "DOWN";
        emit("BTN TEL DOWN");
        if (snapCtrl) snapCtrl.onTelDown();
      }
    } else if (raw === 0 || raw === "KEINE_AKTION") {
      if (lastTel === "DOWN") {
        lastTel = "UP";
        emit("BTN TEL UP");
      } else if (!lastTel) {
        lastTel = "UP";
      }
    }
  }

  function makeDebugWatcher(prefix) {
    const lastByField = {};
    return function (field, v) {
      const s = JSON.stringify(v);
      if (!(field in lastByField)) {
        lastByField[field] = s;
        return;
      }
      if (s !== lastByField[field]) {
        lastByField[field] = s;
        emit("BTNDBG " + prefix + "." + field + " " + s);
      }
    };
  }

  const dbgWatch = makeDebugWatcher("SWPB");

  return nextTick(() => someip.buildProxy(cfg, "1").then((px) => px.init().then(() => px)))
    .then((px) => {
      return nextTick(() => {
        try {
          return px.subscribeToAvailability((a) => {
            const next = !!a;
            if (next !== btnAvail) {
              btnAvail = next;
              emit("BTN_AVAIL " + (next ? "1" : "0"));
            }
          });
        } catch (e) {
          return null;
        }
      })
        .then(() =>
          nextTick(() =>
            px.subscribe({
              name: "statusTelephoneButton",
              onReceive: onTel,
            })
          )
        )
        .then(() => {
          if (!args.btnDebug) return null;
          const extra = [
            "statusPTTButton1",
            "statusSpecialFunctionButton",
            "statusSpecialFunctionButton2",
            "operationSteerWheelFAV",
            "operationSteerWheelFC",
          ].filter((f) => cfg.fields && cfg.fields[f]);
          let p = Promise.resolve();
          extra.forEach((f) => {
            p = p.then(() =>
              nextTick(() =>
                px.subscribe({
                  name: f,
                  onReceive: (v) => dbgWatch(f, v),
                })
              ).catch(() => {})
            );
          });
          return p;
        })
        .then(() => {
          emit("BTN_READY " + loaded.source);
          try {
            if (px.isAvailable && px.isAvailable() && !btnAvail) {
              btnAvail = true;
              emit("BTN_AVAIL 1");
            }
          } catch (e) {
            // ignore
          }
        });
    })
    .then(() => {
      if (!args.btnDebug) return null;
      let fccuLoaded;
      try {
        fccuLoaded = loadConfig(FCCU_IFACE, "statusPushButtonsState", args.fccuConfig, {
          statusPushButtonsState: "rs",
        });
      } catch (e) {
        return null;
      }
      const fccuDbg = makeDebugWatcher("FrontCCU");
      return nextTick(() => someip.buildProxy(fccuLoaded.cfg, "1").then((px) => px.init().then(() => px)))
        .then((px) =>
          nextTick(() =>
            px.subscribe({
              name: "statusPushButtonsState",
              onReceive: (v) => fccuDbg("statusPushButtonsState", v),
            })
          )
        )
        .catch((err) => {
          emit("BTN_ERR fccu: " + (err && err.message ? err.message : String(err)));
        });
    })
    .catch((err) => {
      emit("BTN_ERR " + (err && err.message ? err.message : String(err)));
    });
}

function parseKeySearch(val) {
  if (!val || typeof val !== "object") return null;
  const raw = val.statusKeySearchIndoor;
  if (raw === undefined || raw === null) return null;
  const n = typeof raw === "number" ? raw : KEY_STATES[String(raw)];
  if (typeof n !== "number" || isNaN(n)) return null;
  return { num: n, name: KEY_NAMES[n] || String(raw) };
}

function startKeySearch(args) {
  let loaded;
  try {
    loaded = loadConfig(KEY_IFACE, KEY_FIELD, "", { [KEY_FIELD]: "rs" });
  } catch (err) {
    emit("KEY_ERR config: " + (err && err.message ? err.message : String(err)));
    return Promise.resolve();
  }

  const cfg = loaded.cfg;
  const fieldCfg = cfg.fields && cfg.fields[KEY_FIELD];
  const hasGetter = !!(fieldCfg && fieldCfg.getter);
  const hasEvent = !!(fieldCfg && (fieldCfg.event || fieldCfg.notifier));

  let lastNum = -1;
  let available = false;
  let proxy = null;

  function onSample(v) {
    const k = parseKeySearch(v);
    if (!k) return;
    if (k.num !== lastNum) {
      lastNum = k.num;
      emit("KEY " + k.num + " " + k.name);
    }
  }

  function fetchOnce() {
    if (!proxy || !hasGetter) return;
    try {
      proxy.getValue(KEY_FIELD, 2000).then(onSample).catch(() => {});
    } catch (e) {
      // ignore transient getValue errors
    }
  }

  return nextTick(() => someip.buildProxy(cfg, "1").then((px) => px.init().then(() => px)))
    .then((px) => {
      proxy = px;
      return nextTick(() => {
        try {
          return px.subscribeToAvailability((a) => {
            const next = !!a;
            if (next !== available) {
              available = next;
              emit("KEY_AVAIL " + (next ? "1" : "0"));
            }
            if (next) setImmediate(fetchOnce);
          });
        } catch (e) {
          return null;
        }
      })
        .then(() => (hasEvent ? nextTick(() => px.subscribe({ name: KEY_FIELD, onReceive: onSample })) : null))
        .then(() => px);
    })
    .then((px) => {
      emit("KEY_READY " + loaded.source + " getter=" + (hasGetter ? "1" : "0"));
      try {
        if (px.isAvailable && px.isAvailable() && !available) {
          available = true;
          emit("KEY_AVAIL 1");
          setImmediate(fetchOnce);
        }
      } catch (e) {
        // ignore
      }
      if (hasGetter) {
        const ms = args.pollMs > 0 ? Math.min(args.pollMs, 2000) : 2000;
        setInterval(() => {
          if (available) setImmediate(fetchOnce);
        }, ms);
      }
    })
    .catch((err) => {
      emit("KEY_ERR " + (err && err.message ? err.message : String(err)));
    });
}

function extractBCWidget(v) {
  if (v === undefined || v === null) return null;
  if (typeof v !== "object") return v;
  const keys = ["currentICWidget", "widget", "widgetId", "icWidget", "value", "id"];
  for (let i = 0; i < keys.length; i++) {
    if (v[keys[i]] !== undefined && v[keys[i]] !== null) {
      return v[keys[i]];
    }
  }
  const all = Object.keys(v);
  if (all.length === 1 && v[all[0]] !== undefined) {
    return v[all[0]];
  }
  return JSON.stringify(v);
}

function writeBCState(widget, raw, seq) {
  const payload = JSON.stringify({ widget, raw, seq, at: Date.now() }) + "\n";
  const tmp = BC_STATE_PATH + ".tmp." + process.pid;
  try {
    fs.writeFileSync(tmp, payload, { encoding: "utf8", mode: 0o644 });
    try {
      fs.chmodSync(tmp, 0o644);
    } catch (e) {
      // ignore chmod errors on virtual filesystems
    }
    fs.renameSync(tmp, BC_STATE_PATH);
  } catch (err) {
    try {
      fs.unlinkSync(tmp);
    } catch (e2) {}
    emit("BC_ERR write: " + (err && err.message ? err.message : String(err)));
  }
}

function startHMIContext(args, snapCtrl) {
  const wantBc = !!args.bc;
  const wantSnap = !!snapCtrl;
  if (!wantBc && !wantSnap) return Promise.resolve();

  const attrs = {};
  if (wantBc) attrs.currentICWidget = "rs";
  if (wantSnap) attrs.currentGraphicalContext = "rs";

  let hcCfg;
  let aapCfg = null;
  try {
    hcCfg = generateFromCatalog(HMI_CTX_IFACE, attrs, null, HMI_CTX_INSTANCE).cfg;
  } catch (err) {
    if (wantBc) emit("BC_ERR config: " + (err && err.message ? err.message : String(err)));
    if (wantSnap) emit("SNAP_ERR config: " + (err && err.message ? err.message : String(err)));
    return Promise.resolve();
  }

  if (wantSnap) {
    try {
      aapCfg = generateFromCatalog(
        AAP_MGR_IFACE,
        { isVideoStreaming: "rs" },
        ["requestProjectedUi"],
        AAP_MGR_INSTANCE
      ).cfg;
    } catch (err) {
      emit("SNAP_ERR config: " + (err && err.message ? err.message : String(err)));
      aapCfg = null;
    }
  }

  const hasWidget = wantBc && hcCfg && hcCfg.fields && hcCfg.fields.currentICWidget;
  const hasCtx = wantSnap && hcCfg && hcCfg.fields && hcCfg.fields.currentGraphicalContext;
  let lastBcKey = null;
  let bcSeq = 0;

  function onBCWidget(v) {
    const widget = extractBCWidget(v);
    if (widget === null || widget === undefined) return;
    const key = typeof widget === "object" ? JSON.stringify(widget) : String(widget);
    if (lastBcKey === null) {
      lastBcKey = key;
      bcSeq = 0;
      writeBCState(widget, v, bcSeq);
      emit("BC_WIDGET " + bcSeq + " " + key);
      return;
    }
    if (key !== lastBcKey) {
      lastBcKey = key;
      bcSeq += 1;
      writeBCState(widget, v, bcSeq);
      emit("BC_WIDGET " + bcSeq + " " + key);
    }
  }

  return nextTick(() => someip.buildProxy(hcCfg, HMI_CTX_INSTANCE).then((px) => px.init().then(() => px)))
    .then((px) => {
      let p = Promise.resolve();
      if (hasCtx) {
        p = p.then(() =>
          nextTick(() =>
            px.subscribe({
              name: "currentGraphicalContext",
              onReceive: (v) => snapCtrl.onGraphicalContext(v),
            })
          )
        );
      }
      if (hasWidget) {
        p = p.then(() =>
          nextTick(() =>
            px.subscribe({
              name: "currentICWidget",
              onReceive: onBCWidget,
            })
          )
        );
        if (hcCfg.fields.currentICWidget.getter) {
          p = p.then(() =>
            nextTick(() => px.getValue("currentICWidget", 2000).then(onBCWidget).catch(() => {}))
          );
        }
        p = p.then(() => {
          emit("BC_READY catalog");
        });
      }
      return p;
    })
    .then(() => {
      if (!wantSnap || !aapCfg) return null;
      return nextTick(() => someip.buildProxy(aapCfg, AAP_MGR_INSTANCE).then((px) => px.init().then(() => px)))
        .then((px) => {
          snapCtrl.attachAAP(px);
          return nextTick(() => {
            try {
              return px.subscribeToAvailability((a) => snapCtrl.setAAPAvail(a));
            } catch (e) {
              return null;
            }
          })
            .then(() =>
              nextTick(() =>
                px.subscribe({
                  name: "isVideoStreaming",
                  onReceive: (v) => snapCtrl.onStream(v),
                })
              )
            )
            .then(() => {
              try {
                if (px.isAvailable && px.isAvailable()) {
                  snapCtrl.setAAPAvail(true);
                }
              } catch (e) {
                // ignore
              }
              emit("SNAP_READY catalog");
            });
        });
    })
    .catch((err) => {
      const msg = err && err.message ? err.message : String(err);
      if (wantBc) emit("BC_ERR " + msg);
      if (wantSnap) emit("SNAP_ERR " + msg);
    });
}

function main() {
  const args = parseArgs(process.argv.slice(2));
  const snapCtrl = args.btn && args.telSnapback ? createSnapbackController() : null;
  let p = Promise.resolve();
  if (args.pwf) {
    p = p.then(() => startPWF(args));
  }
  if (args.key) {
    p = p.then(() => startKeySearch(args));
  }
  if (args.btn) {
    p = p.then(() => startButtons(args, snapCtrl));
  }
  if (args.bc || snapCtrl) {
    p = p.then(() => startHMIContext(args, snapCtrl));
  }
  // Keep event loop alive cleanly until parent stops us via SIGKILL.
  setInterval(() => {}, 60000);
}

main();
