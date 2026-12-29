// A summary from the roster. Never request a transcript to draw Activity.
import { dayTime, plural } from "../format.js";
import { state } from "../session.js";
import { card, cardOnce, row } from "./cards.js";

export function activityTab(hire) {
  const active = state.agents.find((a) => a.id === hire.agent)?.last_active;
  return [cardOnce(hire, "activity", [hire.running, hire.waiting, !!hire.failed, hire.at, active, hire.recent], () =>
    card("Activity", {},
      row("Current activity", hire.failed ? "Couldn’t answer the last message" : !hire.running ? "Not running" : hire.waiting ? "Working through messages" : "Ready for messages"),
      row("Unfinished", plural(hire.waiting || 0, "message")),
      active && row("Last active", dayTime(active)),
      hire.at && row("Created", dayTime(hire.at)))),
    hire.recent?.length && cardOnce(hire, "recent", hire.recent, () =>
      card("Recent activity", {}, hire.recent.map((event) =>
        row((event.failed ? "Couldn’t finish " : "Handled ") + plural(event.messages, "message"), dayTime(event.at)))))];
}
