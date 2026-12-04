import type { ReactNode } from "react";
import { DetailTitle, EntityName } from "./Shared/DetailsPage/DetailTitle";
import { AliasList } from "./Shared/DetailsPage/AliasList";
import "./PerformerPresentation.css";

interface IPerformerSummary {
  id: string;
  name: string;
  disambiguation?: string | null;
  scene_count?: number | null;
}

interface IProfile extends IPerformerSummary {
  aliases?: string[] | null;
  details?: string | null;
  gender?: string | null;
  birthdate?: string | null;
  country?: string | null;
}

function sceneCount(count: number) {
  return `${count.toLocaleString()} ${count === 1 ? "scene" : "scenes"}`;
}

/** Embedding hosts own routing, authenticated portraits, and the paged query. */
export function PerformerResults({
  items,
  onOpen,
  portrait,
}: {
  items: IPerformerSummary[];
  onOpen: (id: string) => void;
  portrait: (id: string) => ReactNode;
}) {
  return (
    <ul className="stash-performer-results" aria-label="Performer results">
      {items.map((item) => (
        <li key={item.id}>
          <button type="button" onClick={() => onOpen(item.id)}>
            <span className="stash-performer-portrait">
              {portrait(item.id)}
            </span>
            <span className="stash-performer-caption">
              <span>
                <EntityName {...item} classNamePrefix="performer" />
              </span>
              {item.id.startsWith("-") ? (
                <small>Discovery</small>
              ) : (
                item.scene_count != null && (
                  <small>{sceneCount(item.scene_count)}</small>
                )
              )}
            </span>
          </button>
        </li>
      ))}
    </ul>
  );
}

export function PerformerProfile({
  performer,
  portrait,
  children,
}: {
  performer: IProfile;
  portrait: ReactNode;
  children?: ReactNode;
}) {
  return (
    <article className="stash-performer-profile">
      {portrait && <div className="stash-performer-portrait">{portrait}</div>}
      <div>
        <DetailTitle {...performer} classNamePrefix="performer" />
        <AliasList aliases={performer.aliases ?? undefined} />
        <dl>
          {performer.birthdate && (
            <div>
              <dt>Born</dt>
              <dd>{performer.birthdate}</dd>
            </div>
          )}
          {performer.country && (
            <div>
              <dt>Country</dt>
              <dd>{performer.country}</dd>
            </div>
          )}
          {performer.gender && (
            <div>
              <dt>Gender</dt>
              <dd>{performer.gender.toLowerCase().replaceAll("_", " ")}</dd>
            </div>
          )}
          {!performer.id.startsWith("-") && performer.scene_count != null && (
            <div>
              <dt>Scenes</dt>
              <dd>{performer.scene_count.toLocaleString()}</dd>
            </div>
          )}
        </dl>
        {performer.details && <p>{performer.details}</p>}
        {children}
      </div>
    </article>
  );
}
