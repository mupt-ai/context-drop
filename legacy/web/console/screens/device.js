// Approving the machine a `cdrop join` code is for.

import { $, el, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { slug, working } from "../components/controls.js";
import { pageSelect } from "../components/select.js";
import { sentence, since } from "../format.js";
import { me, orgURL, setOrg } from "../session.js";
import { readStored } from "../storage.js";
import { reachFirst } from "./reach.js";
import { failed, message, problem, solo } from "./solo.js";

const NEW_ORG = "+"; // the choice of a new org; no org's name starts with it

export async function deviceScreen(code) {
  const gone = () => message("Code Expired", "This request expired or was already answered. Run cdrop join on the machine again.");
  let request;
  try {
    request = await api("GET", "device?code=" + encodeURIComponent(code));
  } catch (e) {
    return e.status === 410 ? gone() : failed("Can't Find That Code", sentence(e.message));
  }
  const { machine } = request;
  $("device-code").textContent = code.toUpperCase();
  $("device-machine").textContent = machine;
  $("device-ip").textContent = request.ip || "Unknown";
  const runs = [request.os, request.version].filter(Boolean).join(" · ");
  show("device-runs-row", !!runs);
  $("device-runs").textContent = runs;
  $("device-when").textContent = since(request.requested);
  // Someone else may have started it, hoping the person approves without checking.
  show("device-warning", !!request.other_network);

  const orgs = me.orgs.map((o) => o.id);
  const pick = $("device-org");
  pageSelect(pick);
  const drawPick = (chosen) => {
    pick.replaceChildren(...orgs.map((id) => el("option", { value: id }, id)), el("option", { value: NEW_ORG }, "New Org…"));
    pick.value = chosen;
    show("device-pick", orgs.length > 0);
    show("device-only-new", !orgs.length);
    show("device-new-field", chosen === NEW_ORG);
    $("device-new").required = chosen === NEW_ORG;
  };
  const last = readStored("cd-org");
  drawPick(orgs.includes(last) ? last : orgs[0] || NEW_ORG);
  pick.addEventListener("change", () => {
    drawPick(pick.value);
    if (pick.value === NEW_ORG) $("device-new").focus();
  });

  const answer = (from, call) => working(from, async () => {
    try {
      await call();
    } catch (e) {
      if (e.status === 410) gone();
      else problem("device", e);
    }
  });
  $("device-form").addEventListener("submit", (e) => {
    e.preventDefault();
    answer($("device-approve"), async () => {
      let to = pick.value;
      if (to === NEW_ORG) {
        to = $("device-new").value;
        await api("POST", "orgs", { name: to });
        orgs.push(to); // made: a retry must not make it again
        drawPick(to);
      }
      await api("POST", "device", { code, org: to, approve: true });
      setOrg(to);
      await reachFirst();
      message("Machine Approved", machine + " is joining " + to + ". Finish setting it up in your terminal.", "Open " + to, orgURL(to));
    });
  });
  $("device-cancel").addEventListener("click", (e) => answer(e.currentTarget, async () => {
    await api("POST", "device", { code, approve: false });
    message("Request Cancelled", "Nothing was added. Run cdrop join on the machine to ask again.", "Open the Console", orgs.length && "/");
  }));
  solo("device", "Add " + machine);
}

slug($("device-new"));
