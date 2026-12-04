import React, { PropsWithChildren } from "react";

interface INameProps {
  name: string;
  disambiguation?: string | null;
  classNamePrefix: string;
}

export const EntityName: React.FC<INameProps> = ({
  name,
  disambiguation,
  classNamePrefix,
}) => {
  return (
    <>
      <span className={`${classNamePrefix}-name`}>{name}</span>
      {disambiguation && (
        <span className={`${classNamePrefix}-disambiguation`}>
          {` (${disambiguation})`}
        </span>
      )}
    </>
  );
};

export const DetailTitle: React.FC<PropsWithChildren<INameProps>> = ({
  children,
  ...nameProps
}) => {
  return (
    <h2>
      <EntityName {...nameProps} />
      {children}
    </h2>
  );
};
