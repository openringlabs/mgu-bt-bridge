const fs = require("fs");
const someip = require("/usr/lib/someip.node");

const cfg = JSON.parse(
  fs.readFileSync("/usr/lib/oap-mainapp/src-gen/org_genivi_am_commandinterface_CommandControl.json", "utf8")
);

function finish() {
  // someip.node hangs inside C++ atexit destructors on process.exit(),
  // so terminate cleanly once stdout has been flushed.
  setTimeout(() => process.kill(process.pid, "SIGKILL"), 100);
}

async function main() {
  const cmd = process.argv[2] || "";
  const arg1 = parseInt(process.argv[3] || "0", 10);
  const arg2 = parseInt(process.argv[4] || "0", 10);

  const proxy = await someip.buildProxy(cfg, "1");
  await proxy.init();
  await proxy.waitUntilAvailable();

  if (cmd === "connect") {
    const res = await proxy.callMethod("connect", { sourceID: arg1, sinkID: arg2 });
    const id = (res && res.mainConnectionID) ? res.mainConnectionID : 0;
    const err = (res && res.amError) ? res.amError : "ERR";
    process.stdout.write(`CONNECTED ${id} ${err}\n`, finish);
  } else if (cmd === "disconnect") {
    const res = await proxy.callMethod("disconnect", { mainConnectionID: arg1 });
    const err = (res && res.amError) ? res.amError : "ERR";
    process.stdout.write(`DISCONNECTED ${err}\n`, finish);
  } else {
    process.stdout.write(`ERR unknown cmd ${cmd}\n`, finish);
  }
}

main().catch((e) => {
  process.stdout.write(`ERR ${e}\n`, finish);
});
