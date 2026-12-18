import React from 'react';

interface PluginErrorBoundaryProps {
  fallback: React.ReactNode;
  resetKeys: readonly unknown[];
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

  componentDidUpdate(prevProps: PluginErrorBoundaryProps) {
    const prev = prevProps.resetKeys;
    const next = this.props.resetKeys;
    if (
      this.state.hasError &&
      (prev.length !== next.length || next.some((key, i) => !Object.is(key, prev[i])))
    ) {
      this.setState({ hasError: false });
    }
  }

  render() {
    return this.state.hasError ? this.props.fallback : this.props.children;
  }
}
