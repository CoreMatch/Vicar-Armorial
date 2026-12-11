import { Navigate, useLocation } from 'react-router-dom';

export default function LegacyVicarRedirect() {
  const { search, hash } = useLocation();
  return <Navigate to={{ pathname: '/vicar', search, hash }} replace />;
}
