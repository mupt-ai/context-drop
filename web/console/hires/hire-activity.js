// A summary from the roster. Never request a transcript to draw Activity.
import { dayTime, plural } from "../format.js";
import { card, cardOnce, row } from "./cards.js";

export const activityTab = (hire) => [
  cardOnce(hire, "activity", [hire.running, hire.waiting, !!hire.failed, hire.at], () =>
    card("Activity", {},
      row("Current activity", hire.failed ? "Couldn’t answer the last message" : !hire.running ? "Not running" : hire.waiting ? "Working through messages" : "Ready for messages"),
      row("Unfinished", plural(hire.waiting || 0, "message")),
      hire.at && row("Created", dayTime(hire.at))))];
