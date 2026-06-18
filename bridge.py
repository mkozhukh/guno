#!/usr/bin/env python3
"""
Minimal Python UNO bridge for guno.

Connects to a running LibreOffice instance via UNO, then reads JSON commands
from stdin and writes JSON responses to stdout. Designed to be embedded in
and driven by the Go guno package.

Protocol:
  - One JSON object per line in each direction.
  - Bridge sends {"status":"ready"} once connected to LibreOffice.
  - Go sends {"action":"convert"|"info"|"shutdown", ...}
  - Bridge responds {"status":"ok"|"error", ...}
"""

import argparse
import base64
import json
import os
import sys
import tempfile
import time
import traceback


def _respond(data):
    sys.stdout.write(json.dumps(data, separators=(",", ":")) + "\n")
    sys.stdout.flush()


def _respond_ok(**kwargs):
    _respond({"status": "ok", **kwargs})


def _respond_error(msg, tb=None):
    r = {"status": "error", "error": msg}
    if tb:
        r["traceback"] = tb
    _respond(r)


# ---------------------------------------------------------------------------
# UNO helpers (same logic as unoserver's converter.py / comparer.py)
# ---------------------------------------------------------------------------

DOC_TYPES = {
    "com.sun.star.sheet.SpreadsheetDocument",
    "com.sun.star.text.TextDocument",
    "com.sun.star.presentation.PresentationDocument",
    "com.sun.star.drawing.DrawingDocument",
    "com.sun.star.sdb.DocumentDataSource",
    "com.sun.star.formula.FormulaProperties",
    "com.sun.star.script.BasicIDE",
    "com.sun.star.text.WebDocument",
}


def prop2dict(properties):
    return {p.Name: p.Value for p in properties}


def get_doc_type(doc):
    names = set(doc.getSupportedServiceNames())
    types = DOC_TYPES.intersection(names)
    if types:
        return types.pop()
    raise RuntimeError("Unknown document type")


class Bridge:
    def __init__(self, interface, port):
        import uno
        from com.sun.star.beans import PropertyValue  # noqa: F401

        self.uno = uno
        self.PropertyValue = PropertyValue

        ctx = uno.getComponentContext()
        resolver = ctx.ServiceManager.createInstanceWithContext(
            "com.sun.star.bridge.UnoUrlResolver", ctx
        )
        self.context = resolver.resolve(
            f"uno:socket,host={interface},port={port};urp;StarOffice.ComponentContext"
        )
        self.service = self.context.ServiceManager
        self.desktop = self.service.createInstanceWithContext(
            "com.sun.star.frame.Desktop", self.context
        )
        self.filter_service = self.service.createInstanceWithContext(
            "com.sun.star.document.FilterFactory", self.context
        )
        self.type_service = self.service.createInstanceWithContext(
            "com.sun.star.document.TypeDetection", self.context
        )
        self._export_filters = None
        self._import_filters = None

    # -- filter helpers -----------------------------------------------------

    def _get_available_filters(self, iflags):
        flt_enum = self.filter_service.createSubSetEnumerationByQuery(
            f"getSortedFilterList():iflags={iflags}"
        )
        result = []
        while flt_enum.hasMoreElements():
            result.append(prop2dict(flt_enum.nextElement()))
        return result

    def _get_import_filters(self):
        if self._import_filters is None:
            self._import_filters = self._get_available_filters(1)
        return self._import_filters

    def _get_export_filters(self):
        if self._export_filters is None:
            self._export_filters = self._get_available_filters(2)
        return self._export_filters

    def _get_filter_names(self, filters):
        names = {}
        for flt in filters:
            names[flt["Name"]] = flt["Name"]
            for name in flt.get("UserData", ()):
                if name and name != "true" and "." not in name:
                    names[name] = flt["Name"]
        return names

    def _find_filter(self, import_type, export_type):
        for ef in self._get_export_filters():
            if ef["DocumentService"] == import_type and ef["Type"] == export_type:
                return ef["Name"]
        return None

    # -- commands -----------------------------------------------------------

    def handle_info(self, _cmd):
        config_provider = self.service.createInstanceWithContext(
            "com.sun.star.configuration.ConfigurationProvider", self.context
        )
        prop = self.PropertyValue(
            Name="nodepath", Value="/org.openoffice.Setup/Product"
        )
        config_access = config_provider.createInstanceWithArguments(
            "com.sun.star.configuration.ConfigurationAccess", (prop,)
        )
        version = config_access.getByName("ooSetupVersionAboutBox")

        return {
            "libreoffice_version": version,
            "import_filters": self._get_filter_names(self._get_import_filters()),
            "export_filters": self._get_filter_names(self._get_export_filters()),
        }

    def handle_convert(self, cmd):
        PV = self.PropertyValue
        uno = self.uno

        inpath = cmd.get("inpath")
        indata_b64 = cmd.get("indata")
        outpath = cmd.get("outpath")
        convert_to = cmd.get("convert_to")
        filtername = cmd.get("filtername") or None
        filter_options = cmd.get("filter_options") or []
        update_index = cmd.get("update_index", True)
        infiltername = cmd.get("infiltername") or None
        password = cmd.get("password") or None

        # Decode binary input if provided.
        indata = base64.b64decode(indata_b64) if indata_b64 else None

        # Write input data to a temp file if needed.
        tmp_in = None
        if indata is not None:
            tmp_in = tempfile.NamedTemporaryFile(delete=False)
            tmp_in.write(indata)
            tmp_in.flush()
            tmp_in.close()
            inpath = tmp_in.name

        # Create a temp output file if no outpath given.
        tmp_out = None
        if not outpath:
            suffix = f".{convert_to}" if convert_to else ""
            tmp_out = tempfile.NamedTemporaryFile(suffix=suffix, delete=False)
            tmp_out.close()
            outpath_actual = tmp_out.name
        else:
            outpath_actual = outpath

        try:
            # Build import properties.
            input_props = [PV(Name="ReadOnly", Value=True)]
            if password:
                input_props.append(PV(Name="Password", Value=password))
            if infiltername:
                infilters = self._get_filter_names(self._get_import_filters())
                if infiltername in infilters:
                    input_props.append(
                        PV(Name="FilterName", Value=infilters[infiltername])
                    )
                else:
                    raise ValueError(
                        f"No '{infiltername}' import filter. Available: {sorted(infilters)}"
                    )

            import_url = uno.systemPathToFileUrl(os.path.abspath(inpath))
            document = self.desktop.loadComponentFromURL(
                import_url, "_default", 0, tuple(input_props)
            )
            if document is None:
                raise RuntimeError(f"Could not load document: {inpath}")

            try:
                # Update indexes.
                if update_index:
                    for _ in range(2):
                        try:
                            document.refresh()
                            indexes = document.getDocumentIndexes()
                        except AttributeError:
                            break
                        else:
                            for i in range(indexes.getCount()):
                                indexes.getByIndex(i).update()

                import_type = get_doc_type(document)
                export_url = uno.systemPathToFileUrl(
                    os.path.abspath(outpath_actual)
                )

                # Determine export type.
                if convert_to:
                    base, _ = os.path.splitext(export_url)
                    type_url = f"{base}.{convert_to}"
                else:
                    type_url = export_url
                export_type = self.type_service.queryTypeByURL(type_url)
                if not export_type:
                    raise RuntimeError(f"Unknown export type for: {type_url}")

                # Resolve filter.
                if filtername is not None:
                    avail = self._get_filter_names(self._get_export_filters())
                    if filtername not in avail:
                        raise RuntimeError(
                            f"No '{filtername}' export filter. Available: {sorted(avail)}"
                        )
                else:
                    filtername = self._find_filter(import_type, export_type)
                    if filtername is None:
                        raise RuntimeError(
                            f"No export filter from {import_type} to {export_type}"
                        )

                # Build export properties.
                output_props = [
                    PV(Name="FilterName", Value=filtername),
                    PV(Name="Overwrite", Value=True),
                ]

                export_filter_data = []
                export_filter_options = []
                for option in filter_options:
                    if "=" in option:
                        oname, ovalue = option.split("=", maxsplit=1)
                    else:
                        oname, ovalue = None, option
                    if ovalue == "false":
                        ovalue = False
                    elif ovalue == "true":
                        ovalue = True
                    elif ovalue.isdecimal():
                        ovalue = int(ovalue)

                    if oname is not None:
                        export_filter_data.append(PV(Name=oname, Value=ovalue))
                    else:
                        export_filter_options.append(
                            PV(Name="FilterOptions", Value=ovalue)
                        )

                if export_filter_data:
                    output_props.append(
                        PV(
                            Name="FilterData",
                            Value=uno.Any(
                                "[]com.sun.star.beans.PropertyValue",
                                tuple(export_filter_data),
                            ),
                        )
                    )
                if export_filter_options:
                    output_props.extend(export_filter_options)

                document.storeToURL(export_url, tuple(output_props))
            finally:
                document.close(True)

            # If no outpath was given by caller, read the temp output and return as base64.
            if tmp_out is not None:
                with open(outpath_actual, "rb") as f:
                    data = f.read()
                return {"data": base64.b64encode(data).decode("ascii")}
            else:
                return {}

        finally:
            if tmp_in is not None:
                try:
                    os.unlink(tmp_in.name)
                except OSError:
                    pass
            if tmp_out is not None:
                try:
                    os.unlink(outpath_actual)
                except OSError:
                    pass

    # -- main loop ----------------------------------------------------------

    def run(self):
        for line in sys.stdin:
            line = line.strip()
            if not line:
                continue
            try:
                cmd = json.loads(line)
            except json.JSONDecodeError as e:
                _respond_error(f"invalid JSON: {e}")
                continue

            action = cmd.get("action")
            try:
                if action == "convert":
                    result = self.handle_convert(cmd)
                    _respond_ok(**result)
                elif action == "info":
                    result = self.handle_info(cmd)
                    _respond_ok(**result)
                elif action == "shutdown":
                    _respond_ok()
                    return
                else:
                    _respond_error(f"unknown action: {action}")
            except Exception as e:
                _respond_error(str(e), tb=traceback.format_exc())


# ---------------------------------------------------------------------------
# Entry point
# ---------------------------------------------------------------------------


def main():
    parser = argparse.ArgumentParser(description="guno UNO bridge")
    parser.add_argument("--interface", default="127.0.0.1")
    parser.add_argument("--port", default="2002")
    parser.add_argument(
        "--max-retries",
        type=int,
        default=20,
        help="Max connection attempts to LibreOffice UNO socket",
    )
    parser.add_argument(
        "--retry-interval",
        type=float,
        default=2.0,
        help="Seconds between connection retries",
    )
    args = parser.parse_args()

    # Retry connecting to LibreOffice.
    last_err = None
    for attempt in range(1, args.max_retries + 1):
        try:
            bridge = Bridge(args.interface, args.port)
            break
        except Exception as e:
            last_err = e
            if "Connection refused" in str(e):
                print(
                    f"Waiting for LibreOffice (attempt {attempt}/{args.max_retries})...",
                    file=sys.stderr,
                )
                time.sleep(args.retry_interval)
            else:
                print(
                    f"UNO connection error (attempt {attempt}/{args.max_retries}): {e}",
                    file=sys.stderr,
                )
                time.sleep(args.retry_interval * 2)
    else:
        _respond_error(f"could not connect to LibreOffice after {args.max_retries} attempts: {last_err}")
        sys.exit(1)

    _respond({"status": "ready"})
    bridge.run()


if __name__ == "__main__":
    main()
