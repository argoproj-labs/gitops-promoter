import React from 'react';
import ReactDOM from 'react-dom';
import { FaTimes } from 'react-icons/fa';

const PluginModal: React.FC<{
  title: string;
  onClose: () => void;
  children: React.ReactNode;
}> = ({ title, onClose, children }) => {
  const closeRef = React.useRef<HTMLButtonElement>(null);
  const titleId = React.useId();

  React.useEffect(() => {
    const previous = document.activeElement;
    closeRef.current?.focus();
    return () => {
      if (previous instanceof HTMLElement) previous.focus();
    };
  }, []);

  return ReactDOM.createPortal(
    <div className="hp-plugin-modal" onClick={onClose}>
      <div
        className="hp-plugin-modal__dialog"
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        onClick={(e) => e.stopPropagation()}
        onKeyDown={(e) => {
          if (e.key === 'Escape') {
            e.stopPropagation();
            onClose();
          }
        }}
      >
        <div className="hp-plugin-modal__header">
          <h2 id={titleId} className="hp-plugin-modal__title">
            {title}
          </h2>
          <button
            ref={closeRef}
            type="button"
            className="hp-plugin-modal__close"
            aria-label="Close"
            onClick={onClose}
          >
            <FaTimes aria-hidden="true" />
          </button>
        </div>
        <div className="hp-plugin-modal__body">{children}</div>
      </div>
    </div>,
    document.body,
  );
};

export default PluginModal;
