import React from 'react';

interface PluginErrorBoundaryProps {
  fallback: React.ReactNode;
  children: React.ReactNode;
}

export class PluginErrorBoundary extends React.Component<
  PluginErrorBoundaryProps,
  { hasError: boolean }
> {
  state = { hasError: false };

  static getDerivedStateFromError() {
    return { hasError: true };
  }

  render() {
    return this.state.hasError ? this.props.fallback : this.props.children;
  }
}
