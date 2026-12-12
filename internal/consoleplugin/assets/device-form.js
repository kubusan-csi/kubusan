// SPDX-License-Identifier: Apache-2.0
//
// KubuSAN console plugin: the KubuSanStorage create form (issue #356).
//
// Hand-written SystemJS module on purpose: the repo deliberately has no
// npm/webpack build (a JS toolchain in CI for one form buys nothing a
// reviewed script cannot do), so this file is what the plugin server
// serves verbatim.  It is syntactically a plain script - `node --check`
// parses it, and test/device-form.test.mjs loads it through a tiny
// System.register shim and tests the pure helpers below.
//
// The form replaces the stock YAML create page for
// kubusanstorages via the console.resource/create extension (see
// plugin-manifest.json).  It reads the well-known KubuSanDeviceInventory
// instance (docs/1 "Look first": the operator self-maintains it before
// anything is created) through the console proxy with the signed-in
// user's token - the plugin server itself has no cluster access at all -
// and offers one checkbox per inventorised disk instead of making the
// admin type WWIDs.  The content-confirmation rule of StorageDevice
// (a disk with detectable data needs its own allowExistingContent) is
// mirrored here: such a disk only becomes selectable once its "allow
// overwriting existing data" box is ticked, and the flag lands in the
// submitted CR.  A YAML tab shows the exact document the form state
// describes, so the stock YAML path stays visible at all times.
//
// No JSX (React.createElement), no PatternFly imports: plain markup
// with restrained inline styles keeps this dependency-free beyond the
// two externals the console provides.
System.register(
  ["react", "@openshift-console/dynamic-plugin-sdk"],
  function (exports, module) {
    "use strict";

    var React, createElement, useState, useMemo;
    var useK8sWatchResource, k8sCreate;

    // The well-known device inventory instance (api/v1alpha1/
    // deviceinventory_types.go, shortName kdevinv, internal/common/
    // config DeviceInventoryCRName) and the resource this form creates.
    var INVENTORY = {
      group: "kubusan.io",
      version: "v1alpha1",
      plural: "kubusandeviceinventories",
      name: "device-inventory",
    };
    var STORAGE = {
      group: "kubusan.io",
      version: "v1alpha1",
      plural: "kubusanstorages",
      kind: "KubuSanStorage",
    };
    var DEFAULT_NAMESPACE = "kubusan-system";
    var DEFAULT_CR_NAME = "kubusan-storage";

    // CRD validation patterns mirrored from the Go types so the form
    // refuses what the API server would refuse anyway.
    var WWID_PATTERN = /^[0-9A-Za-z][0-9A-Za-z._:-]*$/;
    var VGNAME_PATTERN = /^[a-zA-Z0-9_][-a-zA-Z0-9+_.]*$/;
    var NAME_PATTERN = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/;

    // ---------- pure helpers (exported for the node test) ----------

    // formatSize renders a byte count the way the label needs it:
    // binary units, one decimal, "size unknown" for absent garbage.
    function formatSize(bytes) {
      if (typeof bytes !== "number" || !isFinite(bytes) || bytes <= 0) {
        return "size unknown";
      }
      var units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
      var value = bytes;
      var i = 0;
      while (value >= 1024 && i < units.length - 1) {
        value = value / 1024;
        i += 1;
      }
      if (i === 0) {
        return Math.round(value) + " B";
      }
      return value.toFixed(1) + " " + units[i];
    }

    // deviceLabel is the row text: '<wwid> — <size> — visible on N
    // node(s)'.  The node count is the sharing picture of the
    // inventory (docs/1): a fully zoned LUN shows every node.
    function deviceLabel(entry) {
      var seen = (entry.seenOnNodes || []).length;
      return (
        entry.wwid +
        " \u2014 " +
        formatSize(entry.sizeBytes) +
        " \u2014 visible on " +
        seen +
        (seen === 1 ? " node" : " nodes")
      );
    }

    // hasLvmData is the inventory's "this disk already carries a PV"
    // signal (pvOnNodes non-empty, or the owning VG reported); it is
    // what forces the per-device content confirmation.
    function hasLvmData(entry) {
      return (entry.pvOnNodes || []).length > 0 || !!entry.vgName;
    }

    // entriesToRows turns status.devices into deterministic form rows
    // (sorted by wwid: the inventory's set order is not).
    function entriesToRows(entries) {
      return (entries || [])
        .slice()
        .sort(function (a, b) {
          if (a.wwid === b.wwid) {
            return 0;
          }
          return a.wwid < b.wwid ? -1 : 1;
        })
        .map(function (entry) {
          return {
            wwid: entry.wwid,
            label: deviceLabel(entry),
            vgName: entry.vgName || "",
            hasData: hasLvmData(entry),
          };
        });
    }

    // devicesFrom collects the submitted spec.devices entries from
    // inventory selections ({wwid -> {selected, allow}}) plus manually
    // added ids.  allowExistingContent is only ever set true (the CRD
    // defaults it away otherwise).
    function devicesFrom(selections, manual) {
      var devices = [];
      Object.keys(selections || {})
        .sort()
        .forEach(function (wwid) {
          var s = selections[wwid];
          if (s && s.selected) {
            devices.push({ wwid: wwid, allowExistingContent: !!s.allow });
          }
        });
      (manual || []).forEach(function (m) {
        if (m && m.wwid) {
          devices.push({ wwid: m.wwid, allowExistingContent: !!m.allow });
        }
      });
      return devices;
    }

    // formToYaml renders the document the form state describes - the
    // YAML tab's degrade path to the stock editor (issue #356: "the
    // form must degrade to the stock YAML editor").
    function formToYaml(state) {
      var lines = [];
      lines.push("apiVersion: " + STORAGE.group + "/" + STORAGE.version);
      lines.push("kind: " + STORAGE.kind);
      lines.push("metadata:");
      lines.push("  name: " + (state.name || DEFAULT_CR_NAME));
      lines.push("  namespace: " + (state.namespace || DEFAULT_NAMESPACE));
      lines.push("spec:");
      lines.push("  vgName: " + (state.vgName || "<volume-group-name>"));
      if (state.metadataSize) {
        lines.push("  metadataSize: " + state.metadataSize);
      }
      if (state.enableSetup) {
        lines.push("  enableSetup: true");
      }
      var devices = state.devices || [];
      if (!devices.length) {
        lines.push("  devices: []");
      } else {
        lines.push("  devices:");
        devices.forEach(function (d) {
          lines.push("    - wwid: " + d.wwid);
          if (d.allowExistingContent) {
            lines.push("      allowExistingContent: true");
          }
        });
      }
      return lines.join("\n") + "\n";
    }

    // validateForm returns human-readable problems, empty when the
    // state would survive CRD validation.
    function validateForm(state) {
      var problems = [];
      var name = state.name || "";
      if (!name) {
        problems.push("a resource name is required");
      } else if (name.length > 253 || !NAME_PATTERN.test(name)) {
        problems.push(
          "the name must be lowercase alphanumeric or '-', start with a letter and end alphanumeric"
        );
      }
      var vg = state.vgName || "";
      if (!vg) {
        problems.push("vgName is required");
      } else if (vg.length > 40 || !VGNAME_PATTERN.test(vg)) {
        problems.push("vgName must be at most 40 characters matching " + String(VGNAME_PATTERN));
      }
      if (state.metadataSize) {
        var size = Number(state.metadataSize);
        if (!/^[0-9]+$/.test(String(state.metadataSize)) || size < 8 || size > 4096) {
          problems.push("metadataSize must be a whole number between 8 and 4096 (MiB)");
        }
      }
      (state.devices || []).forEach(function (d) {
        if (!d.wwid || d.wwid.length > 128 || !WWID_PATTERN.test(d.wwid)) {
          problems.push("'" + d.wwid + "' is not a valid storage device id");
        }
      });
      return problems;
    }

    function specFrom(state) {
      var spec = { vgName: state.vgName, devices: state.devices || [] };
      if (state.metadataSize) {
        spec.metadataSize = Number(state.metadataSize);
      }
      if (state.enableSetup) {
        spec.enableSetup = true;
      }
      return spec;
    }

    // ---------- component ----------

    var styles = {
      form: { maxWidth: "720px" },
      field: { marginBottom: "16px" },
      label: { display: "block", fontWeight: 600, marginBottom: "4px" },
      input: { width: "100%", padding: "6px 8px", boxSizing: "border-box" },
      deviceRow: { padding: "6px 0", borderTop: "1px solid #ededed" },
      badge: {
        display: "inline-block",
        marginLeft: "8px",
        padding: "0 6px",
        borderRadius: "10px",
        background: "#f0ab00",
        color: "#151515",
        fontSize: "12px",
        fontWeight: 600,
      },
      hint: { color: "#6a6e73", fontSize: "13px" },
      alert: {
        margin: "8px 0",
        padding: "10px 12px",
        background: "#fddede",
        border: "1px solid #c9190b",
        color: "#7d1007",
      },
      success: {
        margin: "8px 0",
        padding: "10px 12px",
        background: "#e6f9e6",
        border: "1px solid #3e8635",
        color: "#1e4f18",
      },
      tabs: { marginBottom: "12px" },
      tab: {
        display: "inline-block",
        marginRight: "16px",
        padding: "4px 2px",
        cursor: "pointer",
        fontWeight: 600,
      },
      yaml: {
        width: "100%",
        height: "320px",
        fontFamily: "monospace",
        fontSize: "13px",
        padding: "8px",
        boxSizing: "border-box",
      },
    };

    function DeviceForm(props) {
      var namespace = props.namespace || DEFAULT_NAMESPACE;

      var watchResource = useMemo(
        function () {
          // The SDK watch hook (user token through the console proxy;
          // the plugin deployment itself holds no RBAC).  The
          // namespace key of the resource link is "ns".
          return {
            group: INVENTORY.group,
            version: INVENTORY.version,
            plural: INVENTORY.plural,
            name: INVENTORY.name,
            ns: namespace,
            namespaced: true,
          };
        },
        [namespace]
      );
      var watch = useK8sWatchResource(watchResource);
      var inventory = watch[0];
      var loaded = watch[1];
      var loadError = watch[2];

      var nameState = useState(DEFAULT_CR_NAME);
      var crName = nameState[0];
      var setCrName = nameState[1];
      var vgState = useState("");
      var vgName = vgState[0];
      var setVgName = vgState[1];
      var metaState = useState("");
      var metadataSize = metaState[0];
      var setMetadataSize = metaState[1];
      var setupState = useState(false);
      var enableSetup = setupState[0];
      var setEnableSetup = setupState[1];
      // selections: { wwID -> { selected: bool, allow: bool } }
      var selState = useState({});
      var selections = selState[0];
      var setSelections = selState[1];
      // manual devices the inventory does not know (yet): [{wwid, allow}]
      var manualState = useState([]);
      var manualDevices = manualState[0];
      var setManualDevices = manualState[1];
      var manualInputState = useState("");
      var manualInput = manualInputState[0];
      var setManualInput = manualInputState[1];
      var manualAllowState = useState(false);
      var manualAllow = manualAllowState[0];
      var setManualAllow = manualAllowState[1];
      var errorState = useState("");
      var submitError = errorState[0];
      var setSubmitError = errorState[1];
      var createdState = useState(null);
      var created = createdState[0];
      var setCreated = createdState[1];
      var busyState = useState(false);
      var busy = busyState[0];
      var setBusy = busyState[1];
      var tabState = useState("form");
      var activeTab = tabState[0];
      var setActiveTab = tabState[1];

      var rows = entriesToRows(
        inventory && inventory.status ? inventory.status.devices : []
      );
      var devices = devicesFrom(selections, manualDevices);
      var state = {
        name: crName,
        namespace: namespace,
        vgName: vgName,
        metadataSize: metadataSize,
        enableSetup: enableSetup,
        devices: devices,
      };

      function toggleDevice(wwid, selected) {
        setSelections(function (prev) {
          var next = Object.assign({}, prev);
          var entry = next[wwid] || { selected: false, allow: false };
          entry = { selected: selected, allow: entry.allow };
          next[wwid] = entry;
          return next;
        });
      }

      function toggleAllow(wwid, allow) {
        setSelections(function (prev) {
          var next = Object.assign({}, prev);
          var entry = next[wwid] || { selected: false, allow: false };
          entry = { selected: false, allow: allow };
          // Un-arming the confirmation takes the selection with it:
          // an unconfirmed device must never ride along.
          next[wwid] = entry;
          return next;
        });
      }

      function addManualDevice() {
        var wwid = manualInput.trim();
        if (!wwid) {
          return;
        }
        setManualDevices(function (prev) {
          if (prev.some(function (m) { return m.wwid === wwid; })) {
            return prev;
          }
          return prev.concat([{ wwid: wwid, allow: manualAllow }]);
        });
        setManualInput("");
        setManualAllow(false);
      }

      function removeManualDevice(wwid) {
        setManualDevices(function (prev) {
          return prev.filter(function (m) { return m.wwid !== wwid; });
        });
      }

      function onSubmit(event) {
        event.preventDefault();
        var problems = validateForm(state);
        if (problems.length) {
          setSubmitError(problems.join("; "));
          return;
        }
        setSubmitError("");
        setBusy(true);
        k8sCreate({
          model: {
            group: STORAGE.group,
            version: STORAGE.version,
            plural: STORAGE.plural,
          },
          ns: namespace,
          data: {
            apiVersion: STORAGE.group + "/" + STORAGE.version,
            kind: STORAGE.kind,
            metadata: { name: state.name, namespace: namespace },
            spec: specFrom(state),
          },
        }).then(
          function (obj) {
            setBusy(false);
            setCreated(obj);
            // The console create page navigates back when a callback
            // is supplied; the success panel keeps working without one.
            if (props && typeof props.callback === "function") {
              props.callback(obj);
            }
          },
          function (err) {
            setBusy(false);
            setSubmitError(
              (err && (err.message || err.response)) || String(err)
            );
          }
        );
      }

      if (created) {
        return createElement(
          "div",
          { className: "co-create-page", style: styles.form },
          createElement(
            "div",
            { style: styles.success, role: "status" },
            "KubuSanStorage " + state.name + " created in " + namespace + ". ",
            createElement(
              "a",
              { href: "/k8s/ns/" + namespace + "/" + STORAGE.plural },
              "View all KubuSanStorage resources"
            )
          )
        );
      }

      var inventoryMissing = loaded && (!inventory || !inventory.status ||
        !(inventory.status.devices || []).length);

      function renderDeviceRow(row) {
        var sel = selections[row.wwid] || { selected: false, allow: false };
        var selectable = !row.hasData || sel.allow;
        var children = [
          createElement("input", {
            key: "pick",
            type: "checkbox",
            checked: sel.selected && selectable,
            disabled: !selectable,
            onChange: function (e) {
              toggleDevice(row.wwid, e.target.checked);
            },
          }),
          createElement("span", { style: { marginLeft: "8px" } }, row.label),
        ];
        if (row.hasData) {
          children.push(
            createElement("span", { key: "badge", style: styles.badge }, "has LVM data")
          );
          if (row.vgName) {
            children.push(
              createElement("span", { key: "vg", style: styles.hint }, " " + row.vgName)
            );
          }
          children.push(
            createElement(
              "label",
              { key: "allow", style: { display: "block", marginLeft: "24px" } },
              createElement("input", {
                type: "checkbox",
                checked: sel.allow,
                onChange: function (e) {
                  toggleAllow(row.wwid, e.target.checked);
                },
              }),
              createElement("span", { style: { marginLeft: "6px" } },
                "allow overwriting existing data")
            )
          );
        }
        return createElement("div", { key: row.wwid, style: styles.deviceRow }, children);
      }

      function renderManualRow(m) {
        return createElement(
          "div",
          { key: "manual-" + m.wwid, style: styles.deviceRow },
          createElement("input", {
            type: "checkbox",
            checked: true,
            onChange: function () {
              removeManualDevice(m.wwid);
            },
          }),
          createElement("span", { style: { marginLeft: "8px" } }, m.wwid),
          m.allow
            ? createElement("span", { style: styles.badge }, "content allowed")
            : null,
          createElement(
            "button",
            {
              type: "button",
              style: { marginLeft: "12px" },
              onClick: function () {
                removeManualDevice(m.wwid);
              },
            },
            "remove"
          )
        );
      }

      var formTab = createElement(
        "form",
        { onSubmit: onSubmit, style: styles.form },
        createElement(
          "div",
          { style: styles.field },
          createElement("label", { style: styles.label }, "Name"),
          createElement("input", {
            style: styles.input,
            value: crName,
            onChange: function (e) { setCrName(e.target.value); },
          })
        ),
        createElement(
          "div",
          { style: styles.field },
          createElement("label", { style: styles.label },
            "Volume group name (spec.vgName) *"),
          createElement("input", {
            style: styles.input,
            value: vgName,
            placeholder: "kubusan-vg",
            onChange: function (e) { setVgName(e.target.value); },
          }),
          createElement("p", { style: styles.hint },
            "Must match the lvmVolumeGroup parameter of the StorageClasses that will use it (docs/1).")
        ),
        createElement(
          "div",
          { style: styles.field },
          createElement("label", { style: styles.label },
            "LVM metadata area size, MiB (optional)"),
          createElement("input", {
            style: styles.input,
            type: "number",
            min: 8,
            max: 4096,
            placeholder: "64",
            value: metadataSize,
            onChange: function (e) { setMetadataSize(e.target.value); },
          })
        ),
        createElement(
          "div",
          { style: styles.field },
          createElement(
            "label",
            null,
            createElement("input", {
              type: "checkbox",
              checked: enableSetup,
              onChange: function (e) { setEnableSetup(e.target.checked); },
            }),
            createElement("span", { style: { marginLeft: "6px" } },
              "Authorize onboarding actions (spec.enableSetup)")
          ),
          createElement("p", { style: styles.hint },
            "Until this is set the operator stays strictly read-only; turning it on allows pvcreate/vgcreate/vgextend on the devices listed below.")
        ),
        createElement("h3", null, "Devices"),
        !loaded && !loadError
          ? createElement("p", { style: styles.hint }, "Loading the device inventory\u2026")
          : null,
        loadError
          ? createElement("div", { style: styles.alert },
              "Could not read the device inventory: " + String(loadError) +
              " \u2014 you can still add device ids by hand below.")
          : null,
        inventoryMissing
          ? createElement("p", { style: styles.hint },
              "No inventorised devices reported yet. The operator builds the " +
              "KubuSanDeviceInventory ('kubectl -n " + namespace + " get kdevinv') " +
              "by itself within a minute of the node pods starting; devices appear here as it fills. " +
              "Device ids can also be typed by hand below.")
          : null,
        createElement("div", null, rows.map(renderDeviceRow)),
        createElement("div", null, manualDevices.map(renderManualRow)),
        createElement(
          "div",
          { style: Object.assign({}, styles.field, { marginTop: "12px" }) },
          createElement("label", { style: styles.label }, "add device id"),
          createElement("div", null,
            createElement("input", {
              style: Object.assign({}, styles.input, { display: "inline-block", width: "60%" }),
              value: manualInput,
              placeholder: "36001405f2a\u2026",
              onChange: function (e) { setManualInput(e.target.value); },
            }),
            createElement("button", {
              type: "button",
              style: { marginLeft: "8px" },
              onClick: addManualDevice,
            }, "Add")),
          createElement("label", { style: { display: "block", marginTop: "6px" } },
            createElement("input", {
              type: "checkbox",
              checked: manualAllow,
              onChange: function (e) { setManualAllow(e.target.checked); },
            }),
            createElement("span", { style: { marginLeft: "6px" } },
              "allow overwriting existing data (required for disks with content)"))
        ),
        submitError
          ? createElement("div", { style: styles.alert, role: "alert" }, submitError)
          : null,
        createElement(
          "button",
          { type: "submit", disabled: busy, className: "pf-c-button pf-m-primary" },
          busy ? "Creating\u2026" : "Create"
        )
      );

      var yamlTab = createElement(
        "div",
        { style: styles.form },
        createElement("p", { style: styles.hint },
          "The document the form describes, live. Apply it with kubectl or paste it into the stock YAML editor - the YAML path always stays available."),
        createElement("textarea", {
          style: styles.yaml,
          readOnly: true,
          value: formToYaml(state),
          spellCheck: false,
        })
      );

      return createElement(
        "div",
        { className: "co-create-page" },
        createElement(
          "div",
          { style: styles.tabs, role: "tablist" },
          createElement("span", {
            role: "tab",
            "aria-selected": activeTab === "form",
            style: Object.assign({}, styles.tab,
              activeTab === "form" ? { borderBottom: "2px solid #0066cc" } : {}),
            onClick: function () { setActiveTab("form"); },
          }, "Form"),
          createElement("span", {
            role: "tab",
            "aria-selected": activeTab === "yaml",
            style: Object.assign({}, styles.tab,
              activeTab === "yaml" ? { borderBottom: "2px solid #0066cc" } : {}),
            onClick: function () { setActiveTab("yaml"); },
          }, "YAML")
        ),
        activeTab === "yaml" ? yamlTab : formTab
      );
    }

    return {
      setters: [
        function (m) {
          React = m.default;
          createElement = React.createElement;
          useState = m.useState;
          useMemo = m.useMemo;
        },
        function (m) {
          useK8sWatchResource = m.useK8sWatchResource;
          k8sCreate = m.k8sCreate;
        },
      ],
      execute: function () {
        exports("default", DeviceForm);
        exports("formatSize", formatSize);
        exports("deviceLabel", deviceLabel);
        exports("hasLvmData", hasLvmData);
        exports("entriesToRows", entriesToRows);
        exports("devicesFrom", devicesFrom);
        exports("formToYaml", formToYaml);
        exports("validateForm", validateForm);
      },
    };
  }
);
